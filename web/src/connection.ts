import '../generated/wasm_exec.js'
import remoteUrl from '../generated/remote.wasm?url'
import { DraftEcho } from './draft'
import { editingDraft } from './keyboard'
import { project, type Input, type Projection, type parseLink, type View } from './protocol'

type Transport = {
  send(data: Uint8Array): boolean
  close(): void
}

declare global {
  var Go: new () => { importObject: WebAssembly.Imports; run(instance: WebAssembly.Instance): Promise<void> }
  var startAngelaRemote: (
    address: string,
    key: Uint8Array,
    receive: (data: Uint8Array) => void,
    sent: () => void,
    disconnected: () => void,
  ) => Transport | null
}

let runtime: Promise<void> | undefined
async function loadTransport() {
  const go = new Go()
  const response = await fetch(remoteUrl)
  const { instance } = await WebAssembly.instantiate(await response.arrayBuffer(), go.importObject)
  void go.run(instance)
}

export type Connection = {
  close(): void
  send(input: Input, view: View): void
}

function isPNG(input: Input) {
  return input.kind === 'paste' && 'png' in input.payload
}

function argumentForm({ screen, panel }: View) {
  if (screen.focus !== 'dialog' || panel.id !== 'arguments' || panel.loading) return
  // NOTE: Only multi-field argument forms append the focus index to the dialog ID.
  return panel.request_id?.match(/^(panel:\d+):\d+$/)?.[1]
}

function isArgumentText(input: Input) {
  if (input.kind === 'paste') return 'text' in input.payload
  if (input.kind !== 'key') return false
  const { text, ctrl, alt, super: meta, request_id, option_id } = input.payload
  return !!text && !ctrl && !alt && !meta && !request_id && !option_id
}

export function connect(
  pairing: NonNullable<ReturnType<typeof parseLink>>,
  update: (view: View | null) => void,
  disconnected: (reason: string) => void,
): Connection {
  let transport: Transport | null = null
  let sending = false
  let closed = false
  let state: Projection | undefined
  const echo = new DraftEcho()
  let pending: Input[] = []
  let timer: number | undefined
  let nextSlot = 0
  let historyTimeout: number | undefined

  function render(view: View | null) {
    update(echo.display(view))
  }

  function requestHistory(cursor: string) {
    pending.push({ kind: 'history', payload: { history_cursor: cursor } })
    historyTimeout = window.setTimeout(() => {
      const view = state?.view
      if (!state || !view?.history || view.history.next !== cursor) return
      state.view = { ...view, history: { ...view.history, status: 'error' } }
      render(state.view)
    }, 15000)
    if (timer === undefined) drain()
  }

  // NOTE: A click across a 64-row picker can exceed the host's 60-input burst.
  function drain() {
    timer = undefined
    if (sending || !pending.length || !transport) return
    const now = performance.now()
    const delay = nextSlot - now - 300
    if (delay > 0) {
      timer = window.setTimeout(drain, delay)
      return
    }
    nextSlot = Math.max(now, nextSlot) + 10
    sending = true
    const data = new TextEncoder().encode(JSON.stringify(pending.shift()))
    if (!transport.send(data)) close('Could not send the input. Reconnect to continue.')
  }

  function sent() {
    sending = false
    drain()
  }

  const timeout = window.setTimeout(
    () => close('Connection timed out. Check the address and sharing status.'),
    15000,
  )

  function close(reason = '') {
    if (closed) return
    closed = true
    clearTimeout(timeout)
    clearTimeout(timer)
    clearTimeout(historyTimeout)
    pending.length = 0
    echo.clear()
    pairing.key.fill(0)
    transport?.close()
    transport = null
    state = undefined
    disconnected(reason)
  }

  function receive(plain: Uint8Array) {
    if (closed) return
    try {
      const previous = state?.view
      const event = JSON.parse(new TextDecoder('utf-8', { fatal: true }).decode(plain))
      state = project(state, event)
      const current = state.view
      if (current === previous && event.kind !== 'paste') return
      const reset = event.kind === 'snapshot' || previous?.screen.session_id !== current?.screen.session_id
      const newHistory = reset || previous?.screen.history_cursor !== current?.screen.history_cursor
      if (newHistory || current?.history?.status !== 'loading') {
        clearTimeout(historyTimeout)
        pending = pending.filter((input) => input.kind !== 'history')
      }
      if (!current || !previous || reset) {
        echo.clear()
        pending.length = 0
      } else if (
        previous.editor.shell_mode !== current.editor.shell_mode ||
        (!current.screen.supports_images && pending.some(isPNG))
      ) {
        echo.clear()
        pending = pending.filter((input) => input.kind === 'history')
      } else if (
        previous.screen.focus !== current.screen.focus ||
        previous.panel.id !== current.panel.id ||
        previous.panel.request_id !== current.panel.request_id
      ) {
        echo.clear()
        // NOTE: Only literal draft input can follow a completion popup, never Enter or Tab.
        const draft = editingDraft(previous) && editingDraft(current)
        const form = argumentForm(previous)
        const sameForm = !!form && form === argumentForm(current)
        pending = pending.filter(
          (input) =>
            input.kind === 'history' ||
            (sameForm && isArgumentText(input)) ||
            (draft && (isPNG(input) || (input.kind === 'key' && input.payload.key === 'extended'))),
        )
      } else if (current.editor !== previous.editor) {
        echo.reconcile(current.editor)
      } else if (event.kind === 'key' || event.kind === 'paste') {
        echo.clear()
      }
      clearTimeout(timeout)
      render(current)
      if (newHistory && current?.history?.status === 'loading' && current.history.next)
        requestHistory(current.history.next)
    } catch {
      close('Could not verify the terminal response. Check your pairing link and reconnect.')
    }
  }

  async function open() {
    await (runtime ??= loadTransport())
    if (closed) return
    transport = startAngelaRemote(pairing.address, pairing.key, receive, sent, () =>
      close(
        state
          ? 'Disconnected. Sharing may have stopped or another device took control.'
          : 'Could not connect. Check the link, sharing status and browser network permissions.',
      ),
    )
    pairing.key.fill(0)
    if (!transport) throw new Error()
  }
  open().catch(() => {
    runtime = undefined
    close('Unable to start the secure connection. Check that WebAssembly and WebSockets are allowed.')
  })

  return {
    close,
    send(input, view) {
      // NOTE: Drop late clipboard and pointer events from an earlier screen.
      if (
        !transport ||
        !state?.view ||
        state.view.screen !== view.screen ||
        state.view.panel !== view.panel
      )
        return
      if (input.kind === 'history') {
        const { history } = state.view
        if (!history || history.status === 'loading' || input.payload.history_cursor !== history.next) return
        state.view = { ...state.view, history: { ...history, status: 'loading' } }
        render(state.view)
        return requestHistory(input.payload.history_cursor)
      }
      if (pending.length >= 64) return close('Too many pending inputs. Reconnect to continue.')
      pending.push(input)
      if (timer === undefined) drain()
      if (state?.view && echo.preview(state.view, input)) render(state.view)
    },
  }
}
