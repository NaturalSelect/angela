export type Screen = {
  page: 'landing' | 'chat'
  width: number
  height: number
  focus: 'editor' | 'chat' | 'dialog' | 'question' | 'none'
  session_id: string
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
  options?: { id?: string; label: string; description?: string; selected?: boolean; disabled?: boolean }[]
  fields?: { label: string; value: string; focused: boolean; cursor: number }[]
}

type Viewport = { follow: boolean; selected: string; offset: number; items: Item[] }
export type View = { screen: Screen; editor: Editor; panel: Panel; viewport: Viewport }
export type Projection = { seq: number; view: View | null }
type RemoteEvent = {
  seq: number
  kind: string
  payload: {
    paused?: boolean
    screen?: Screen
    editor?: Editor
    panel?: Panel
    viewport?: Omit<Viewport, 'items'> & { ids: string[] | null; items?: Item[] }
  }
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
  let viewport = screen?.session_id === base?.screen.session_id ? base?.viewport : undefined
  if (payload.viewport) {
    const { ids, items, follow, selected, offset } = payload.viewport
    const index = new Map(viewport?.items.map((item) => [item.id, item]))
    for (const item of items ?? []) index.set(item.id, item)
    const ordered = (ids ?? []).map((id) => {
      const item = index.get(id)
      if (!item) throw new Error('Missing visible message')
      return item
    })
    viewport = { follow, selected, offset, items: ordered }
  }
  if (!screen || !editor || !panel || !viewport) throw new Error('Incomplete snapshot')
  return { seq, view: { screen, editor, panel, viewport } }
}

export type Modifiers = { ctrl?: boolean; alt?: boolean; shift?: boolean; super?: boolean }
export type Input =
  | {
      kind: 'key' | 'key_release'
      payload: Modifiers & { key: string; text?: string; repeat?: boolean; request_id?: string; option_id?: string }
    }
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
