import { memo, useLayoutEffect, useRef, useState } from 'react'
import {
  ArrowDown,
  ArrowUp,
  Check,
  ChevronsDown,
  CircleAlert,
  CircleSlash,
  File,
  History,
  LoaderCircle,
  Shield,
  SquareTerminal,
  Terminal,
} from 'lucide-react'
import Markdown from 'react-markdown'
import remarkGfm from 'remark-gfm'
import { chatKeyAction } from './keyboard'
import type { Item, MessagePage, Send, View } from './protocol'

const toolStates = {
  success: [Check, 'Done'],
  running: [LoaderCircle, 'Running'],
  error: [CircleAlert, 'Failed'],
  awaiting_permission: [Shield, 'Awaiting permission'],
  canceled: [CircleSlash, 'Canceled'],
} as const

const Message = memo(function Message({ item, selected }: { item: Item; selected: boolean }) {
  const { id, role, text, status, attachments } = item
  if (role === 'tool') {
    const [Icon, label] = toolStates[status as keyof typeof toolStates] ?? [Terminal, status]
    const pendingBash = item.tool === 'Bash' && (status === 'running' || status === 'awaiting_permission')
    return (
      <div className="tool" data-id={id} data-status={status} aria-current={selected}>
        <Icon className={status === 'running' ? 'spin' : undefined} />
        {item.tool}
        {label && <small>{label}</small>}
        {text && pendingBash && !item.input_rewritten && <small>Original model request:</small>}
        {item.input_rewritten && <small>A hook changed the input. Original command:</small>}
        {text && <code className="plain">{text}</code>}
      </div>
    )
  }
  const author = role === 'assistant' ? 'Angela' : role === 'user' ? 'You' : role.replace('_', ' ')
  if (!text && !status && !attachments?.length) return null
  return (
    <article className={role} data-id={id} data-status={status} aria-label={author} aria-current={selected}>
      {role === 'side_question' && <small>Side question</small>}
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
}: {
  items: Item[] | MessagePage
  selected?: string
}) {
  return Array.from(items.values(), (item) => (
    <Message key={item.id} item={item} selected={selected === item.id} />
  ))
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

  return { log, terminal, send: route, latest }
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
  const { log, terminal, send } = navigation
  const lastWheel = useRef(0)
  const lastTop = useRef(0)
  const [following, setFollowing] = useState(true)
  const anchor = useRef<{ id: string; top: number } | null>(null)
  const local = !!history && !terminal
  const pages = local ? history.pages : undefined
  const items = local && history.tail ? history.tail : viewport.items
  const selected = screen.focus === 'chat' ? viewport.selected : undefined
  const follow = local || (viewport.follow && (!terminal || !selected || selected === items.at(-1)?.id))

  function wheel(button: 'up' | 'down') {
    send({
      kind: 'wheel',
      payload: { x: Math.floor(screen.width / 2), y: Math.floor(screen.height / 2), button },
    })
  }
  function latest() {
    anchor.current = null
    setFollowing(true)
    log.current!.scrollTop = log.current!.scrollHeight
    navigation.latest()
  }
  function rememberPosition() {
    const el = log.current!
    const top = el.getBoundingClientRect().top
    let node = el.querySelector('[data-id]')
    while (node && node.getBoundingClientRect().bottom <= top) node = node.nextElementSibling
    anchor.current = node
      ? { id: node.getAttribute('data-id')!, top: node.getBoundingClientRect().top - top }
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
    if (modal || !follow || !following) return
    const el = log.current!
    const observer = new ResizeObserver(() => {
      el.scrollTop = el.scrollHeight
    })
    observer.observe(el)
    return () => observer.disconnect()
  }, [follow, following, modal])
  useLayoutEffect(() => {
    if (modal) return
    const el = log.current!
    const saved = anchor.current
    if (local && saved && history.status === 'ready') {
      // NOTE: The anchor may have moved from the live window to an older page.
      const node = el.querySelector(`[data-id="${CSS.escape(saved.id)}"]`)
      if (node) el.scrollTop += node.getBoundingClientRect().top - el.getBoundingClientRect().top - saved.top
      anchor.current = null
    } else if (follow && following) el.scrollTop = el.scrollHeight
    else if (!follow) el.querySelector('[aria-current=true]')?.scrollIntoView({ block: 'nearest' })
    lastTop.current = el.scrollTop
  }, [pages, items, follow, following, local, history?.status, modal, viewport.selected])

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
            <p>Start a conversation or open a session from Actions.</p>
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
            <Messages items={items} selected={selected} />
          </div>
        )}
      </div>
      {screen.page === 'chat' && (
        <div className="scroll-controls">
          {(!following || terminal || screen.focus === 'chat') && (
            <button title="Follow latest" onClick={latest}>
              <ChevronsDown /> Follow latest
            </button>
          )}
          <span className="spacer" />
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
