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
  agent_name?: string
  model_name?: string
  model_provider?: string
  model_variant?: string
  model_locked?: boolean
  model_notice?: string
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
  thinking?: string
  thinking_seconds?: number
  tool?: string
  target?: string
  input_rewritten?: boolean
  status?: string
  attachments?: string[]
}

// NOTE: The host identifies session actions by title under the same panel ID.
export const sessionTitles = {
  session: 'Sessions',
  rename: 'Rename session',
  delete: 'Delete selected session? (y/n)',
}

export function editingSession(panel: Panel) {
  return (
    panel.id === 'session' && (panel.title === sessionTitles.rename || panel.title === sessionTitles.delete)
  )
}

export function isSettingsPicker(panel: Panel) {
  return panel.id === 'notifications' || panel.id === 'data-masking'
}

const modelPanels = new Map([
  ['models', 'catalog'],
  ['variants', 'variant'],
  ['stack-variants', 'stack'],
  ['agent-model-agents', 'agent'],
  ['agent-model-models', 'catalog'],
  ['agent-model-variants', 'variant'],
  ['agent-model-stack-variants', 'stack'],
])

export function modelPicker({ panel, screen }: View) {
  const kind = modelPanels.get(panel.id)
  if (!kind) return
  const enabled = !!panel.request_id && (!screen.model_locked || panel.id.startsWith('agent-model-'))
  const row = panel.options?.[panel.selected]
  const canUseRow = enabled && !!row?.id && !row.disabled && !row.unavailable_reason
  // NOTE: Enter applies the whole stack, even if the filter hides every row.
  const canConfirm = canUseRow || (enabled && kind === 'stack' && !panel.options?.length)
  return { kind, canUseRow, canConfirm }
}

export function modelDetails(screen: Screen) {
  return [screen.model_name, screen.model_provider, screen.model_variant].filter(Boolean).join(' · ')
}

export type Panel = {
  id: string
  title?: string
  text?: string
  request_id?: string
  loading?: boolean
  input?: string
  cursor: number
  selected: number
  options?: {
    id?: string
    label: string
    description?: string
    selected?: boolean
    disabled?: boolean
    unavailable_reason?: string
    control?: 'path' | 'access' | 'remove' | 'add' | 'network' | 'socket' | 'continue'
    field_index?: number
  }[]
  fields?: { label: string; value: string; focused: boolean; cursor: number }[]
}

type Viewport = { follow: boolean; selected: string; offset: number; items: Item[] }
type ItemDelta = { ids: string[] | null; items?: Item[] }
export type HistoryPage = ItemDelta & { mode: 'tail' | 'older' | 'error'; cursor: string; next_cursor?: string }
export type MessagePage = ReadonlyMap<string, Item>
type History = {
  pages: MessagePage[]
  tail?: Item[]
  next?: string
  status: 'loading' | 'ready' | 'error'
}
export type Turn = {
  usage?: string
  cost?: string
  elapsed?: string
  queued?: number
  todos_done?: number
  todos_total?: number
  escape?: 'stop' | 'confirm' | 'restore'
}
export type Details = {
  open: boolean
  project?: string
  version?: string
  todos?: { text: string; status: string }[]
  todos_total?: number
  files?: { path: string; added: number; removed: number }[]
  files_total?: number
  lsp?: { name: string; state: string; errors: number; warnings: number }[]
  lsp_total?: number
  mcp?: { name: string; state: string; tools: number; prompts: number; resources: number }[]
  mcp_total?: number
  skills?: { name: string; state: string }[]
  skills_total?: number
}
type SessionStatus = {
  session_title?: string
  turn?: Turn
  details?: Details
  notice?: { level?: 'info' | 'success' | 'error' | 'warning'; text?: string; pending?: boolean }
}
export type DraftText = { text: string; cursor: number }
export type View = SessionStatus & {
  screen: Screen
  activity: string
  editor: Editor
  panel: Panel
  viewport: Viewport
  history?: History
  inputSeq?: number
  draftPreview?: DraftText
}
export type Projection = { seq: number; view: View | null }
type RemoteEvent = {
  seq: number
  kind: string
  payload: SessionStatus & {
    paused?: boolean
    screen?: Screen
    activity?: string
    editor?: Editor
    panel?: Panel
    viewport?: Omit<Viewport, 'items'> & ItemDelta
    history?: HistoryPage
  }
}

function itemIndex(items: Item[] = []) {
  const index = new Map<string, Item>()
  for (const item of items) index.set(item.id, item)
  return index
}

function orderedItems(index: Map<string, Item>, { ids, items }: ItemDelta) {
  for (const item of items ?? []) index.set(item.id, item)
  return (ids ?? []).map((id) => {
    const item = index.get(id)
    if (!item) throw new Error('Missing message')
    return item
  })
}

function patchPages(pages: MessagePage[], patches: Item[]) {
  let result = pages
  for (const [i, page] of pages.entries()) {
    let copy: Map<string, Item> | undefined
    for (const item of patches) {
      if (!page.has(item.id)) continue
      copy ??= new Map(page)
      copy.set(item.id, item)
    }
    if (copy) {
      if (result === pages) result = pages.slice()
      result[i] = copy
    }
  }
  return result
}

// NOTE: Batch displaced messages so a single append rarely changes pages.
const pageSize = 64

function projectTail(history: History, page: HistoryPage): History {
  let { pages, tail: previous = [] } = history
  let index = itemIndex(previous)
  if (!history.tail) {
    return { pages, tail: orderedItems(index, page), next: page.next_cursor, status: 'ready' }
  }

  // NOTE: Only a wider prefix can reclaim older rows. Appends never search pages.
  const order = page.ids ?? []
  const overlap = order.findIndex((id) => index.has(id))
  if (overlap > 0) {
    const entering = order.slice(0, overlap)
    const from = pages.findIndex((p) => entering.some((id) => p.has(id)))
    if (from >= 0) {
      previous = pages.slice(from).flatMap((p) => [...p.values()]).concat(previous)
      pages = pages.slice(0, from)
      index = itemIndex(previous)
    }
  }

  const ids = new Set(order)
  const patches = page.items?.filter((item) => !ids.has(item.id) && !index.has(item.id))
  const tail = orderedItems(index, page)
  const start = previous.findIndex((item) => ids.has(item.id))
  if (start < 0) return { ...history, pages: [], tail }
  if (patches?.length) pages = patchPages(pages, patches)
  if (!start) return { ...history, pages, tail }

  // NOTE: Queued prompts may vanish or reuse an ID before persistence.
  const prefix: Item[] = []
  for (let i = 0; i < start; i++) {
    const item = previous[i]
    if (item.status === 'queued') continue
    prefix.push(index.get(item.id)!)
    if (prefix.length === pageSize) {
      if (pages === history.pages) pages = pages.slice()
      pages.push(itemIndex(prefix))
      prefix.length = 0
    }
  }
  return { ...history, pages, tail: prefix.concat(tail) }
}

function projectHistory(cursor: string, history: History, page?: HistoryPage): History {
  if (!page) return history
  if (page.mode === 'tail') return page.cursor === cursor ? projectTail(history, page) : history
  if (page.cursor !== history.next || history.status === 'ready') return history
  if (page.mode === 'error') return { ...history, status: 'error' }
  if (!history.tail) return history
  const seen = itemIndex(history.tail)
  const older = new Map<string, Item>()
  for (const item of orderedItems(new Map(), page)) {
    if (item.status === 'queued' || seen.has(item.id) || history.pages.some((p) => p.has(item.id))) continue
    older.set(item.id, item)
  }
  const pages = older.size ? [older, ...history.pages] : history.pages
  return { pages, tail: history.tail, next: page.next_cursor, status: 'ready' }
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
    viewport = { follow, selected, offset, items: orderedItems(itemIndex(viewport?.items), payload.viewport) }
  }
  if (!screen || !editor || !panel || !viewport) throw new Error('Incomplete snapshot')
  const cursor = screen.history_cursor
  let history: History | undefined
  if (cursor) {
    const prior = session?.screen.history_cursor === cursor ? session.history : undefined
    history = projectHistory(cursor, prior ?? { pages: [], next: cursor, status: 'loading' }, payload.history)
  }
  // NOTE: A key at the scroll boundary can be acknowledged without a viewport delta.
  const inputSeq = kind === 'key' || kind === 'wheel' ? seq : session?.inputSeq
  const activity = payload.activity ?? session?.activity ?? ''
  // NOTE: Each status section replaces its previous value, even when empty.
  const session_title = payload.session_title ?? session?.session_title
  const turn = payload.turn ?? session?.turn
  const details = payload.details ?? session?.details
  const notice = payload.notice ?? session?.notice
  if (
    session &&
    screen === session.screen &&
    editor === session.editor &&
    panel === session.panel &&
    viewport === session.viewport &&
    history === session.history &&
    activity === session.activity &&
    session_title === session.session_title &&
    turn === session.turn &&
    details === session.details &&
    notice === session.notice &&
    inputSeq === session.inputSeq
  ) {
    return { seq, view: session }
  }
  return {
    seq,
    view: { screen, activity, editor, panel, viewport, history, inputSeq, session_title, turn, details, notice },
  }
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
    const match = /^(wss?:\/\/([^/?#@\\\s]+)\/ws)#([\w-]{43})$/.exec(socket)
    if (!match) return null
    const [, address, authority, token] = match
    const url = new URL(address)
    // NOTE: URL expands numeric aliases like 127.1 before the host check.
    if (/^[0-9.]+$/.test(url.hostname) && authority.split(':', 1)[0] !== url.hostname) return null
    if (url.protocol === 'ws:' && url.hostname !== '127.0.0.1') return null
    const raw = atob(token.replaceAll('-', '+').replaceAll('_', '/'))
    return { address, host: url.host, key: Uint8Array.from(raw, (ch) => ch.charCodeAt(0)) }
  } catch {
    return null
  }
}
