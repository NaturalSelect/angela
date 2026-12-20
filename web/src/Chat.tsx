import { memo, useLayoutEffect, useMemo, useRef, useState } from 'react'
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
import type { Item, Press, Send, View } from './protocol'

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
    return (
      <div className="tool" data-id={id} data-status={status} aria-current={selected}>
        <Icon className={status === 'running' ? 'spin' : undefined} />
        {item.tool}
        {label && <small>{label}</small>}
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

export function Chat({ view, send, press, modal }: { view: View; send: Send; press: Press; modal: boolean }) {
  const { viewport, screen, history } = view
  const log = useRef<HTMLDivElement>(null)
  const lastWheel = useRef(0)
  const lastTop = useRef(0)
  const [terminal, setTerminal] = useState(false)
  const [following, setFollowing] = useState(true)
  const anchor = useRef<{ node: Element; top: number } | null>(null)
  const local = !!history && !terminal
  const items = local && history.items ? history.items : viewport.items
  const follow = local || viewport.follow
  const selected = screen.focus === 'chat' ? viewport.selected : undefined
  const messages = useMemo(
    () => items.map((item) => <Message key={item.id} item={item} selected={selected === item.id} />),
    [items, selected],
  )

  function wheel(button: 'up' | 'down') {
    if (history) setTerminal(true)
    send({
      kind: 'wheel',
      payload: { x: Math.floor(screen.width / 2), y: Math.floor(screen.height / 2), button },
    })
  }
  function latest() {
    setTerminal(false)
    setFollowing(true)
    log.current!.scrollTop = log.current!.scrollHeight
    if (!local || screen.focus === 'chat') press('end', { ctrl: true })
  }
  function rememberPosition() {
    const el = log.current!
    const top = el.getBoundingClientRect().top
    let node = el.querySelector('[data-id]')
    while (node && node.getBoundingClientRect().bottom <= top) node = node.nextElementSibling
    anchor.current = node ? { node, top: node.getBoundingClientRect().top - top } : null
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
      if (saved.node.isConnected)
        el.scrollTop += saved.node.getBoundingClientRect().top - el.getBoundingClientRect().top - saved.top
      anchor.current = null
    } else if (follow && following) el.scrollTop = el.scrollHeight
    else if (!follow) el.querySelector('[aria-current=true]')?.scrollIntoView({ block: 'nearest' })
    lastTop.current = el.scrollTop
  }, [items, follow, following, local, history?.status, modal, viewport.selected])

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
            {messages}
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
