import { lazy, Suspense, useCallback, useEffect, useRef, useState } from 'react'
import { flushSync } from 'react-dom'
import { createRoot } from 'react-dom/client'
import {
  ArrowRight,
  CircleHelp,
  Clipboard,
  Link2,
  LoaderCircle,
  LockKeyhole,
  Power,
  ScanLine,
  ShieldCheck,
  SquareTerminal,
  X,
} from 'lucide-react'
import portrait from '../../docs/assets/angela.png'
import { connect, type Connection } from './connection'
import { parseLink, type View } from './protocol'
import { Workspace } from './Workspace'
import './style.css'

const Scanner = lazy(() => import('./Scanner'))

function Guide() {
  const dialog = useRef<HTMLDialogElement>(null)
  return (
    <>
      <button className="quiet" onClick={() => dialog.current?.showModal()}>
        <CircleHelp /> How to connect
      </button>
      <dialog ref={dialog} aria-label="How to connect">
        <div className="row">
          <h2>How to connect</h2>
          <button aria-label="Close" onClick={() => dialog.current?.close()}>
            <X />
          </button>
        </div>
        <ol>
          <li>
            In your Angela terminal, run <code>/remote</code> and choose <strong>Continue</strong>.
          </li>
          <li>
            Review the access warning and choose <strong>Start sharing</strong>.
          </li>
          <li>
            Use <strong>Copy 2</strong> to copy the link, or scan the QR code here. Check the host before
            connecting.
          </li>
        </ol>
        <p>
          Local links only work on the same device. For another device, configure a trusted WSS proxy in the
          terminal first.
        </p>
        <p>
          Keep the link private. It controls the entire process, including approvals. Disconnecting does not
          stop sharing. Use <code>/remote</code> locally to replace or revoke it.
        </p>
      </dialog>
    </>
  )
}

function Pairing({
  error,
  start,
}: {
  error: string
  start: (pair: NonNullable<ReturnType<typeof parseLink>>) => void
}) {
  const [scan, setScan] = useState(false)
  const [notice, setNotice] = useState(error)
  const [host, setHost] = useState('')
  const input = useRef<HTMLInputElement>(null)
  const fill = useCallback((value: string) => {
    const pair = parseLink(value)
    setScan(false)
    setNotice(pair ? '' : 'Use the full pairing link from /remote, including the part after #.')
    setHost(pair?.host ?? '')
    if (input.current) input.current.value = pair ? value.trim() : ''
  }, [])

  return (
    <main className="landing">
      <section className="pairing">
        <div className="art" aria-hidden="true">
          <div className="orbit">
            <div className="portrait">
              <img src={portrait} alt="" />
            </div>
          </div>
          <span className="spark first" />
          <span className="spark second" />
          <span className="spark third" />
        </div>
        <form
          onSubmit={(e) => {
            e.preventDefault()
            const pair = parseLink(input.current!.value)
            if (!pair) return fill('')
            input.current!.value = ''
            start(pair)
          }}
        >
          <h1>Connect to Angela</h1>
          <p>
            Start sharing with <code>/remote</code> in your terminal, then use the pairing link or QR code.
          </p>
          <div className="tabs">
            <button
              type="button"
              aria-pressed={!scan}
              onClick={() => {
                setScan(false)
                setNotice('')
              }}
            >
              <Link2 /> Pairing link
            </button>
            <button
              type="button"
              aria-pressed={scan}
              onClick={() => {
                setScan(true)
                setNotice('')
              }}
            >
              <ScanLine /> Scan QR
            </button>
          </div>
          {scan && (
            <Suspense fallback={<p>Loading scanner…</p>}>
              <Scanner onScan={fill} />
            </Suspense>
          )}
          <div hidden={scan}>
            <div className="link-input">
              <input
                type="password"
                autoComplete="off"
                spellCheck={false}
                ref={input}
                aria-label="Pairing link"
                placeholder="Paste pairing link"
                onInput={(e) => {
                  setNotice('')
                  setHost(parseLink(e.currentTarget.value)?.host ?? '')
                }}
              />
              <button
                type="button"
                title="Paste from clipboard"
                aria-label="Paste from clipboard"
                onClick={async () => {
                  try {
                    fill(await navigator.clipboard.readText())
                  } catch {
                    setNotice('Clipboard access blocked. Paste the link manually.')
                  }
                }}
              >
                <Clipboard />
              </button>
            </div>
            {host && (
              <div className="host">
                <SquareTerminal /> {host}
              </div>
            )}
            {notice && <p role="alert">{notice}</p>}
            <button type="submit" className="primary connect">
              Connect <ArrowRight />
            </button>
          </div>
          <small>
            <LockKeyhole /> End-to-end encrypted · Link not saved
          </small>
        </form>
      </section>
    </main>
  )
}

function App() {
  const connection = useRef<Connection | null>(null)
  const [host, setHost] = useState('')
  const [view, setView] = useState<View | null>()
  const [error, setError] = useState('')
  const status = !host ? 'Offline' : view ? 'Connected' : view === null ? 'Paused' : 'Connecting'
  useEffect(() => {
    const leave = () => connection.current?.close()
    window.addEventListener('pagehide', leave)
    return () => {
      window.removeEventListener('pagehide', leave)
      leave()
    }
  }, [])

  return (
    <>
      <header>
        <div className="brand">
          <SquareTerminal />
          <strong>Angela</strong>
          <span>Remote Control</span>
        </div>
        <div className="row">
          <span className="status" data-status={status}>
            {status}
          </span>
          {host ? (
            <button className="quiet" aria-label="Disconnect" onClick={() => connection.current?.close()}>
              <Power />
              <span>Disconnect</span>
            </button>
          ) : (
            <Guide />
          )}
        </div>
      </header>
      {!host ? (
        <Pairing
          error={error}
          start={(pair) => {
            setHost(pair.host)
            // NOTE: Commit the input target before the next browser key event.
            connection.current = connect(
              pair,
              (next) => flushSync(() => setView(next)),
              (reason) => {
                connection.current = null
                setView(undefined)
                setHost('')
                setError(reason)
              },
            )
          }}
        />
      ) : view ? (
        <Workspace host={host} view={view} send={(input) => connection.current?.send(input, view)} />
      ) : (
        <main className="waiting" role="status">
          {view === null ? (
            <>
              <ShieldCheck />
              <h2>Sharing paused</h2>
              <p>Close the private screen on the host to resume control.</p>
            </>
          ) : (
            <>
              <LoaderCircle className="spin" />
              <h2>Connecting securely</h2>
              <p>{host}</p>
            </>
          )}
        </main>
      )}
    </>
  )
}

if (window.self === window.top) createRoot(document.getElementById('root')!).render(<App />)
