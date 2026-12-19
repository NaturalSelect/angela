import '../generated/wasm_exec.js'
import noiseUrl from '../generated/remote.wasm?url'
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
  const pending: Input[] = []
  let timer: number | undefined
  let nextSlot = 0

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
    pending.length = 0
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
      state = project(state, JSON.parse(new TextDecoder('utf-8', { fatal: true }).decode(plain)))
      if (
        !state.view ||
        previous?.screen.session_id !== state.view.screen.session_id ||
        previous?.screen.focus !== state.view.screen.focus ||
        previous?.panel.id !== state.view.panel.id ||
        previous?.panel.request_id !== state.view.panel.request_id
      )
        pending.length = 0
      clearTimeout(timeout)
      update(state.view)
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
      if (pending.length >= 64) return close('Too many pending inputs. Reconnect to continue.')
      pending.push(input)
      if (timer === undefined) drain()
    },
  }
}
