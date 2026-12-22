export type Screen = {
  page: 'landing' | 'chat'
  width: number
  height: number
  focus: 'editor' | 'chat' | 'dialog' | 'question' | 'none'
  session_id: string
  history_cursor?: string
  permission_mode: string
  sandbox: boolean
  busy: boolean
  supports_images: boolean
}

type Editor = {
  draft: string
  line: number
  column: number
  shell_mode: boolean
  attachment_count: number
  attachments?: string[]
}
export type Item = {
  id: string
  role: string
  text?: string
  tool?: string
  status?: string
  attachments?: string[]
}

export type Panel = {
  id: string
  title?: string
  text?: string
  request_id?: string
  input?: string
  cursor: number
  selected: number
  options?: {
    id?: string
    label: string
    description?: string
    selected?: boolean
    disabled?: boolean
    control?: 'path' | 'access' | 'remove' | 'add' | 'network' | 'socket' | 'continue'
    field_index?: number
  }[]
  fields?: { label: string; value: string; focused: boolean; cursor: number }[]
}

type Viewport = { follow: boolean; selected: string; offset: number; items: Item[] }
type ItemDelta = { ids: string[] | null; items?: Item[] }
type HistoryPage = ItemDelta & { mode: 'tail' | 'older' | 'error'; cursor: string; next_cursor?: string }
type History = { items?: Item[]; next?: string; status: 'loading' | 'ready' | 'error' }
export type View = {
  screen: Screen
  editor: Editor
  panel: Panel
  viewport: Viewport
  history?: History
  inputSeq?: number
}
export type Projection = { seq: number; view: View | null }
type RemoteEvent = {
  seq: number
  kind: string
  payload: {
    paused?: boolean
    screen?: Screen
    editor?: Editor
    panel?: Panel
    viewport?: Omit<Viewport, 'items'> & ItemDelta
    history?: HistoryPage
  }
}

function orderedItems(previous: Item[] = [], { ids, items }: ItemDelta) {
  const index = new Map(previous.map((item) => [item.id, item]))
  for (const item of items ?? []) index.set(item.id, item)
  const ordered = (ids ?? []).map((id) => {
    const item = index.get(id)
    if (!item) throw new Error('Missing message')
    return item
  })
  return { ordered, index }
}

function projectHistory(cursor: string, history: History, page?: HistoryPage): History {
  if (!page) return history
  if (page.mode === 'tail') {
    if (page.cursor !== cursor) return history
    const { ordered: tail, index } = orderedItems(history.items, page)
    if (!history.items) return { items: tail, next: page.next_cursor, status: 'ready' }

    // NOTE: The live window replaces the old suffix, including transient queued messages.
    const ids = new Set(page.ids)
    const start = history.items.findIndex((item) => ids.has(item.id))
    const prefix: Item[] = []
    for (let i = 0; i < start; i++) {
      const item = history.items[i]
      if (item.status !== 'queued') prefix.push(index.get(item.id)!)
    }
    return { ...history, items: prefix.concat(tail) }
  }
  if (page.cursor !== history.next || history.status === 'ready') return history
  if (page.mode === 'error') return { ...history, status: 'error' }
  if (!history.items) return history
  const seen = new Set(history.items.map((item) => item.id))
  const older = orderedItems([], page).ordered.filter((item) => !seen.has(item.id))
  return { items: older.concat(history.items), next: page.next_cursor, status: 'ready' }
}

export function project(previous: Projection | undefined, event: RemoteEvent): Projection {
  const { seq, kind, payload } = event
  const snapshot = kind === 'snapshot'
  if (
    !Number.isSafeInteger(seq) ||
    (previous && seq !== previous.seq + 1) ||
    (!previous?.view && !snapshot)
  ) {
    throw new Error('Expected an ordered snapshot')
  }
  if (kind === 'pause' || payload.paused) return { seq, view: null }

  const base = snapshot ? null : previous?.view
  const screen = payload.screen ?? base?.screen
  const editor = payload.editor ?? base?.editor
  const panel = payload.panel ?? base?.panel
  const session = screen?.session_id === base?.screen.session_id ? base : null
  let viewport = session?.viewport
  if (payload.viewport) {
    const { follow, selected, offset } = payload.viewport
    viewport = { follow, selected, offset, items: orderedItems(viewport?.items, payload.viewport).ordered }
  }
  if (!screen || !editor || !panel || !viewport) throw new Error('Incomplete snapshot')
  const cursor = screen.history_cursor
  let history: History | undefined
  if (cursor) {
    const prior = session?.screen.history_cursor === cursor ? session.history : undefined
    history = projectHistory(cursor, prior ?? { next: cursor, status: 'loading' }, payload.history)
  }
  // NOTE: A key at the scroll boundary can be acknowledged without a viewport delta.
  const inputSeq = kind === 'key' || kind === 'wheel' ? seq : session?.inputSeq
  return { seq, view: { screen, editor, panel, viewport, history, inputSeq } }
}

export type Modifiers = { ctrl?: boolean; alt?: boolean; shift?: boolean; super?: boolean }
export type Input =
  | {
      kind: 'key' | 'key_release'
      payload: Modifiers & {
        key: string
        text?: string
        repeat?: boolean
        request_id?: string
        option_id?: string
      }
    }
  | { kind: 'history'; payload: { history_cursor: string } }
  | { kind: 'paste'; payload: { text: string } | { png: string } }
  | { kind: 'wheel'; payload: { x: number; y: number; button: 'up' | 'down' } }
export type Send = (input: Input) => void
export type Press = (key: string, mods?: Modifiers) => void

export function parseLink(value: string, site: string) {
  const link = value.trim()
  const prefix = site + '#connect='
  try {
    const socket = link.startsWith(prefix) ? decodeURIComponent(link.slice(prefix.length)) : link
    const match = /^(wss?:\/\/[^/?#@\\\s]+\/ws)#([\w-]{43})$/.exec(socket)
    if (!match) return null
    const [, address, token] = match
    const url = new URL(address)
    if (url.protocol === 'ws:' && url.hostname !== '127.0.0.1') return null
    const raw = atob(token.replaceAll('-', '+').replaceAll('_', '/'))
    return { address, host: url.host, key: Uint8Array.from(raw, (ch) => ch.charCodeAt(0)) }
  } catch {
    return null
  }
}
