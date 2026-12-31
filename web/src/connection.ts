import '../generated/wasm_exec.js'
import noiseUrl from '../generated/remote.wasm?url'
import { DraftEcho } from './draft'
import { editingDraft } from './keyboard'
import { project, type Input, type Projection, type parseLink, type View } from './protocol'

type Noise = {
  first: Uint8Array<ArrayBuffer>
  call(op: 'finish' | 'encrypt' | 'decrypt', bytes: Uint8Array): Uint8Array<ArrayBuffer> | null
  call(op: 'close'): void
}

declare global {
  var Go: new () => { importObject: WebAssembly.Imports; run(instance: WebAssembly.Instance): Promise<void> }
  var startAngelaNoise: (key: Uint8Array) => Noise | null
}

let runtime: Promise<void> | undefined
async function loadNoise() {
  const go = new Go()
  const response = await fetch(noiseUrl)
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

export function connect(
  pairing: NonNullable<ReturnType<typeof parseLink>>,
  update: (view: View | null) => void,
  disconnected: (reason: string) => void,
): Connection {
  let socket: WebSocket | undefined
  let noise: Noise | null = null
  let closed = false
  let state: Projection | undefined
  let handshake = true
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
    while (pending.length && noise && socket?.readyState === WebSocket.OPEN) {
      const now = performance.now()
      const delay = nextSlot - now - 300
      if (delay > 0) {
        timer = window.setTimeout(drain, delay)
        return
      }
      nextSlot = Math.max(now, nextSlot) + 10
      const wire = noise.call('encrypt', new TextEncoder().encode(JSON.stringify(pending.shift())))
      if (!wire) return close('Could not encrypt the input. Reconnect to continue.')
      socket.send(wire)
    }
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
    noise?.call('close')
    noise = null
    state = undefined
    socket?.close()
    disconnected(reason)
  }

  function receive({ data }: MessageEvent) {
    if (closed) return
    try {
      if (!(data instanceof ArrayBuffer) || !noise) throw new Error()
      if (handshake) {
        const last = noise.call('finish', new Uint8Array(data))
        if (!last) throw new Error()
        socket!.send(last)
        handshake = false
        return
      }
      const plain = noise.call('decrypt', new Uint8Array(data))
      if (!plain) throw new Error()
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
        pending = pending.filter(
          (input) =>
            input.kind === 'history' ||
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
    await (runtime ??= loadNoise())
    if (closed) return
    noise = startAngelaNoise(pairing.key)
    pairing.key.fill(0)
    if (!noise) throw new Error()
    socket = new WebSocket(pairing.address)
    socket.binaryType = 'arraybuffer'
    socket.onopen = () => {
      if (noise) socket!.send(noise.first)
    }
    socket.onmessage = receive
    socket.onclose = () =>
      close(
        state
          ? 'Disconnected. Sharing may have stopped or another device took control.'
          : 'Could not connect. Check the link, sharing status and browser network permissions.',
      )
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
        !noise ||
        !state?.view ||
        socket?.readyState !== WebSocket.OPEN ||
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
