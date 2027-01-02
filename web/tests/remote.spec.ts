import { execFile, spawn } from 'node:child_process'
import { join } from 'node:path'
import { createInterface } from 'node:readline'
import { promisify } from 'node:util'
import { expect, test, type Page } from '@playwright/test'
import { DraftEcho } from '../src/draft'
import { chatRows, summarizeSteps } from '../src/rows'
import { parseLink, project, type HistoryPage, type Item, type Projection, type Screen } from '../src/protocol'

const site = 'https://naturalselect.github.io/angela/'
const screen: Screen = {
  page: 'landing',
  width: 96,
  height: 30,
  focus: 'editor',
  session_id: '',
  permission_mode: 'manual',
  sandbox: false,
  busy: false,
  supports_images: false,
}
const snapshot = {
  screen,
  editor: { draft: '', line: 0, column: 0, shell_mode: false, attachment_count: 0 },
  panel: { id: '', selected: 0, cursor: 0 },
  viewport: { follow: true, selected: '', offset: 0, ids: null },
}

async function openClient(page: Page, entry = site) {
  await page.route('**/*', (route) => {
    const url = route.request().url()
    if (!url.startsWith(site)) return route.abort()
    return route.fulfill({ path: 'dist/' + (url.slice(site.length) || 'index.html') })
  })
  await page.goto(entry)
}

test('pairing requires a fragment and rejects insecure public endpoints', () => {
  const fragment = '#' + 'A'.repeat(43)
  const raw = 'wss://host.invalid/ws' + fragment
  const direct = site + '#connect=wss://host.invalid/ws%23' + fragment.slice(1)
  expect(parseLink(raw, site)?.address).toBe('wss://host.invalid/ws')
  expect(parseLink(direct, site)).toEqual(parseLink(raw, site))
  for (const invalid of [
    'wss://host.invalid/ws',
    'ws://host.invalid/ws' + fragment,
    'wss://user@host.invalid/ws' + fragment,
    'wss://host.invalid/ws?key=test' + fragment,
    direct.replace('wss:', 'ws:'),
    direct.replace(site, 'https://other.invalid/'),
    direct.replace('/angela/', '/other/'),
    direct.replace('#connect=', '?connect='),
    direct.replace('%23', '%zz'),
  ]) {
    expect(parseLink(invalid, site)).toBeNull()
  }
})

test('pairing rejects numeric host aliases before connecting', async ({ page }) => {
  await openClient(page)
  const input = page.getByLabel('Pairing link')
  const preview = page.locator('.host')
  const fragment = '#' + 'A'.repeat(43)
  for (const [address, expected] of [
    ['ws://127.0.0.1:8080', '127.0.0.1:8080'],
    ['wss://127.0.0.1:443', '127.0.0.1'],
    ['wss://127.0.0.1:08443', '127.0.0.1:8443'],
    ['wss://123.example', '123.example'],
    ['wss://remote.0xg', 'remote.0xg'],
    ['wss://bücher.example1', 'xn--bcher-kva.example1'],
  ]) {
    const link = `${address}/ws${fragment}`
    expect(parseLink(link, site)?.host).toBe(expected)
    await input.fill(link)
    await expect(preview).toHaveText(expected)
  }
  for (const address of [
    'ws://127.1:8080', 'wss://127.1', 'wss://127.0.0.1.', 'wss://2130706433',
    'wss://0177.0.0.1', 'wss://0x7f000001', 'wss://remote.123', 'wss://remote.09.',
    'wss://remote.0x', 'wss://remote.0XfF:443', 'wss://remote.１２３', 'wss://127。1',
    'wss://１２７.0.0.1', 'wss://127%2e0%2e0%2e1',
  ]) {
    const link = `${address}/ws${fragment}`
    expect(parseLink(link, site), address).toBeNull()
    await input.fill(link)
    await expect(preview).toHaveCount(0)
  }
})

test('viewport deltas are ordered, evict invisible content and require a fresh snapshot on resume', () => {
  const a = { id: 'a', role: 'assistant', text: 'old' }
  const b = { id: 'b', role: 'tool' }
  const first = project(undefined, {
    seq: 8,
    kind: 'snapshot',
    payload: { ...snapshot, viewport: { ...snapshot.viewport, ids: ['a', 'b'], items: [a, b] } },
  })
  const next = project(first, {
    seq: 9,
    kind: 'result',
    payload: {
      viewport: { ...snapshot.viewport, ids: ['b', 'a'], items: [{ ...a, text: 'new' }] },
    },
  })
  expect(next.view?.viewport.items).toEqual([b, { ...a, text: 'new' }])
  const empty = project(next, { seq: 10, kind: 'result', payload: { viewport: snapshot.viewport } })
  expect(empty.view?.viewport.items).toEqual([])
  expect(() =>
    project(empty, { seq: 11, kind: 'result', payload: { viewport: { ...snapshot.viewport, ids: ['a'] } } }),
  ).toThrow()
  expect(() => project(next, { seq: 12, kind: 'result', payload: {} })).toThrow()
  const paused = project(next, { seq: 10, kind: 'pause', payload: { paused: true } })
  expect(paused.view).toBeNull()
  expect(() => project(paused, { seq: 11, kind: 'key', payload: snapshot })).toThrow()
})

test('Backspace on an empty draft keeps typing visible before the host replies', () => {
  const view = project(undefined, { seq: 1, kind: 'snapshot', payload: snapshot }).view!
  const echo = new DraftEcho()
  const type = (key: string, text?: string) => echo.preview(view, { kind: 'key', payload: { key, text } })
  expect(type('backspace')).toBe(false)
  expect(echo.display(view)).toBe(view)
  expect(type('a', 'a')).toBe(true)
  expect(echo.display(view)?.draftPreview).toEqual({ text: 'a', cursor: 1 })
  expect(type('left')).toBe(false)
  expect(type('b', 'b')).toBe(false)
  expect(echo.display(view)?.draftPreview?.text).toBe('a')
})

test('release acknowledgments advance the sequence without redrawing an unchanged view', () => {
  const first = project(undefined, { seq: 1, kind: 'snapshot', payload: snapshot })
  const release = project(first, { seq: 2, kind: 'key_release', payload: {} })
  expect(release.view).toBe(first.view)
  const editor = { ...snapshot.editor, draft: 'a', column: 1 }
  const changed = project(release, { seq: 3, kind: 'key_release', payload: { editor } })
  expect(changed.view?.editor).toEqual(editor)
  expect(project(changed, { seq: 4, kind: 'key', payload: {} }).view?.inputSeq).toBe(4)
})

test('activity deltas preserve the input target and clear on completion or a fresh snapshot', () => {
  const first = project(undefined, { seq: 1, kind: 'snapshot', payload: snapshot })
  expect(first.view?.activity).toBe('')
  const tick = project(first, { seq: 2, kind: 'result', payload: { activity: 'Thinking (6s)' } })
  expect(tick.view?.screen).toBe(first.view?.screen)
  expect(tick.view?.activity).toBe('Thinking (6s)')
  const next = project(tick, { seq: 3, kind: 'message', payload: { viewport: snapshot.viewport } })
  expect(next.view?.activity).toBe('Thinking (6s)')
  expect(project(next, { seq: 4, kind: 'result', payload: { activity: '' } }).view?.activity).toBe('')
  expect(project(next, { seq: 4, kind: 'snapshot', payload: snapshot }).view?.activity).toBe('')
})

test('chat steps group adjacent tools and thinking without duplicating a mixed reply', () => {
  const original = { id: 'a', role: 'assistant', thinking: 'First', thinking_seconds: 5 }
  const read = { id: 'b', role: 'tool', tool: 'Read', target: 'main.go', status: 'success' }
  const failed = { id: 'c', role: 'tool', tool: 'Bash', text: 'go test', status: 'error' }
  const reply = { id: 'd', role: 'assistant', thinking: 'Next', thinking_seconds: 7, text: 'Answer' }
  const old = { id: 'old', role: 'assistant', text: 'Older host' }
  const rows = chatRows([original, read, { id: 'empty', role: 'assistant' }, failed, reply, read, old])
  expect(rows).toMatchObject([
    { kind: 'steps', steps: [original, read, failed, reply] },
    { kind: 'message', item: reply },
    { kind: 'steps', steps: [read] },
    { kind: 'message', item: old },
  ])
  expect(summarizeSteps([original, read, failed, reply])).toBe('Thought for 12s · 2 tools · 1 failed')
  expect(summarizeSteps([read])).toBe('1 tool')
  expect(summarizeSteps([{ ...original, thinking_seconds: undefined }])).toBe('Thought')
})

function historySnapshot(items: Item[]) {
  return project(undefined, {
    seq: 1,
    kind: 'snapshot',
    payload: {
      ...snapshot,
      screen: { ...screen, page: 'chat', session_id: 's', history_cursor: 'sub' },
      history: {
        mode: 'tail',
        cursor: 'sub',
        ids: items.map((item) => item.id),
        items,
        next_cursor: 'first',
      },
    },
  })
}

test('session status deltas replace independent sections without disturbing history or input', () => {
  const first = historySnapshot([{ id: 'latest', role: 'assistant', text: 'Working' }])
  const details = { open: true, project: 'Initial', files_total: 8 }
  const notice = { text: 'Generating title', pending: true }
  const active = project(first, {
    seq: 2, kind: 'result',
    payload: { session_title: 'Original', turn: { usage: '12%', escape: 'stop' }, details, notice },
  })
  const tick = project(active, { seq: 3, kind: 'result', payload: { turn: { elapsed: '2s' } } })
  expect(tick.view!.turn).toEqual({ elapsed: '2s' })
  expect(tick.view!.details).toBe(details)
  expect(tick.view!.notice).toBe(notice)
  expect(tick.view!.session_title).toBe('Original')
  const renamed = project(tick, { seq: 4, kind: 'session', payload: { session_title: 'Updated' } })
  expect(renamed.view!.session_title).toBe('Updated')
  expect(renamed.view!.turn).toBe(tick.view!.turn)
  const done = project(renamed, { seq: 5, kind: 'result', payload: { notice: { text: 'Done' } } })
  expect(done.view!.notice).toEqual({ text: 'Done' })
  const closed = project(done, { seq: 6, kind: 'result', payload: { details: { open: false } } })
  expect(closed.view!.details).toEqual({ open: false })
  const clear = project(closed, { seq: 7, kind: 'result', payload: { session_title: '', turn: {}, notice: {} } })
  expect(clear.view!.session_title).toBe('')
  expect(clear.view!.details).toBe(closed.view!.details)
  expect(clear.view!.turn).toEqual({})
  expect(clear.view!.notice).toEqual({})
  for (const key of ['screen', 'editor', 'panel', 'history', 'viewport'] as const) {
    expect(clear.view![key]).toBe(first.view![key])
  }
  expect(project(clear, { seq: 8, kind: 'result', payload: {} }).view).toBe(clear.view)
})

test('legacy snapshots, resume and session switches never inherit session status', () => {
  const legacy = { ...snapshot, screen: { ...screen, session_id: 'first' } }
  const active = project(undefined, {
    seq: 1, kind: 'snapshot',
    payload: {
      ...legacy, session_title: 'Private', turn: { escape: 'confirm' },
      details: { open: true }, notice: { text: 'Private' },
    },
  })
  const paused = project(active, { seq: 2, kind: 'pause', payload: { paused: true } })
  expect(paused.view).toBeNull()
  const switched = project(active, {
    seq: 2, kind: 'session', payload: { screen: { ...screen, session_id: 'second' }, viewport: snapshot.viewport },
  })
  for (const state of [
    switched,
    project(active, { seq: 2, kind: 'snapshot', payload: legacy }),
    project(paused, { seq: 3, kind: 'snapshot', payload: legacy }),
    project(undefined, { seq: 1, kind: 'snapshot', payload: legacy }),
  ]) {
    expect(state.view!.session_title).toBeUndefined()
    expect(state.view!.turn).toBeUndefined()
    expect(state.view!.details).toBeUndefined()
    expect(state.view!.notice).toBeUndefined()
  }
})

function loading(state: Projection): Projection {
  const view = state.view!
  return { ...state, view: { ...view, history: { ...view.history!, status: 'loading' } } }
}

function historyEvent(state: Projection, history: HistoryPage) {
  return project(state, { seq: state.seq + 1, kind: 'history', payload: { history } })
}

function historyItems(state: Projection) {
  const { pages, tail } = state.view!.history!
  return pages.flatMap((page) => [...page.values()]).concat(tail!)
}

test('tail patches update shared messages without replacing pagination or adding unknown IDs', () => {
  const running = { id: 'agent', role: 'tool', status: 'running' }
  const latest = { id: 'latest', role: 'assistant', text: 'Latest' }
  const initial = historySnapshot([running, latest])
  const done = { ...running, status: 'success' }
  const tail = { mode: 'tail' as const, cursor: 'sub', ids: ['latest'], items: [done, { ...done, id: 'unknown' }] }
  const shifted = project(initial, { seq: 2, kind: 'result', payload: { history: tail } })
  expect(historyItems(shifted)).toEqual([done, latest])
  expect(historyItems(initial)).toEqual([running, latest])
  const retried = project(shifted, {
    seq: 3,
    kind: 'result',
    payload: { history: { ...tail, items: [latest], next_cursor: 'replacement' } },
  })
  expect(retried.view?.history?.next).toBe('first')
  expect(historyItems(retried)).toEqual([done, latest])
})

test('long history reuses pages while streaming and patches only pages with shared IDs', () => {
  const latest = { id: 'latest', role: 'assistant', text: 'First' }
  const running = { id: 'agent', role: 'tool', status: 'running' }
  const question = { id: 'side', role: 'side_question', text: 'Waiting' }
  let state = historySnapshot([latest])
  for (let i = 0; i < 128; i++) {
    const items: Item[] = Array.from({ length: 64 }, (_, j) => ({ id: `${i}:${j}`, role: 'user' }))
    if (i === 0) items[0] = running
    if (i === 127) items[0] = question
    state = historyEvent(loading(state), {
      mode: 'older',
      cursor: state.view!.history!.next!,
      next_cursor: `before:${i}`,
      ids: items.map((item) => item.id),
      items,
    })
  }
  const before = state.view!.history!
  const tail = { mode: 'tail' as const, cursor: 'sub', ids: ['latest'] }
  const update = { ...latest, text: 'Streaming' }
  const streamed = historyEvent(state, { ...tail, items: [update] })
  expect(streamed.view!.history!.pages).toBe(before.pages)
  expect(streamed.view!.history!.tail).toEqual([update])
  expect(before.tail).toEqual([latest])

  const done = { ...running, status: 'success' }
  const answered = { ...question, text: 'Answered' }
  const unknown = { ...done, id: 'unknown' }
  const patched = historyEvent(streamed, { ...tail, items: [done, unknown, answered] })
  const { pages, tail: live } = patched.view!.history!
  expect(pages).toHaveLength(128)
  expect(pages[0].get('side')).toBe(answered)
  expect(pages[127].get('agent')).toBe(done)
  expect(pages[0].get('127:1')).toBe(before.pages[0].get('127:1'))
  expect(pages.slice(1, -1).every((page, i) => page === before.pages[i + 1])).toBe(true)
  expect(before.pages[0].get('side')).toBe(question)
  expect(before.pages[127].get('agent')).toBe(running)
  expect(pages.some((page) => page.has('unknown'))).toBe(false)
  expect(live).toEqual([update])
})

test('ordinary text updates and appends never search older pages', () => {
  const first = { id: 'first', role: 'assistant', text: 'start' }
  const second = { id: 'second', role: 'user', text: 'question' }
  const initial = historySnapshot([first])
  const pages = new Proxy(initial.view!.history!.pages, {
    get() { throw new Error('Unexpected older page access') },
  })
  initial.view!.history!.pages = pages
  const tail = { mode: 'tail' as const, cursor: 'sub' }
  const streamed = historyEvent(initial, { ...tail, ids: ['first'], items: [{ ...first, text: 'finished' }] })
  const appended = historyEvent(streamed, { ...tail, ids: ['first', 'second'], items: [second] })
  expect(appended.view!.history!.pages === pages).toBe(true)
  expect(appended.view!.history!.tail).toEqual([{ ...first, text: 'finished' }, second])
})

test('tail slides batch displaced messages, drop queued items and reclaim a page on expansion', () => {
  const items = Array.from({ length: 133 }, (_, i) => ({ id: String(i), role: 'assistant' }))
  const queued = { id: 'queued', role: 'user', status: 'queued' }
  const initial = historySnapshot([queued, ...items.slice(0, 3)])
  let state = initial
  for (let i = 3; i < items.length; i++) {
    state = historyEvent(state, {
      mode: 'tail',
      cursor: 'sub',
      ids: items.slice(i - 2, i + 1).map((item) => item.id),
      items: [items[i]],
    })
  }
  const { pages, tail } = state.view!.history!
  expect(pages.map((page) => page.size)).toEqual([64, 64])
  expect(tail).toEqual(items.slice(128))
  expect(historyItems(state)).toEqual(items)
  expect(historyItems(initial)).toEqual([queued, ...items.slice(0, 3)])

  const wider = historyEvent(state, {
    mode: 'tail', cursor: 'sub', ids: items.slice(126).map((item) => item.id),
  })
  expect(wider.view!.history!.pages).toHaveLength(1)
  expect(wider.view!.history!.pages[0]).toBe(pages[0])
  expect(historyItems(wider)).toEqual(items)
  expect(pages[1].get('126')).toBe(items[126])
})

test('history retries keep the pending cursor and ignore duplicate or stale pages', () => {
  const latest = { id: 'latest', role: 'assistant', text: 'Latest' }
  const older = { id: 'older', role: 'user', text: 'Earlier' }
  const initial = historySnapshot([latest])
  const error = historyEvent(loading(initial), { mode: 'error', cursor: 'first', ids: null })
  const retry = historyEvent(loading(error), {
    mode: 'tail', cursor: 'sub', next_cursor: 'replacement', ids: ['latest'], items: [latest],
  })
  expect(error.view!.history!.status).toBe('error')
  expect(retry.view!.history!.status).toBe('loading')
  expect(retry.view!.history!.next).toBe('first')
  const page = {
    mode: 'older' as const, cursor: 'first', next_cursor: 'more', ids: ['older', 'older', 'latest'],
    items: [older, { ...latest, text: 'Stale' }],
  }
  const loaded = historyEvent(retry, page)
  expect(historyItems(loaded)).toEqual([older, latest])
  expect(loaded.view!.history!.tail).toBe(retry.view!.history!.tail)
  expect(historyEvent(loaded, page).view!.history).toBe(loaded.view!.history)
  const pending = loading(loaded)
  expect(historyEvent(pending, page).view!.history).toBe(pending.view!.history)
  const stale = historyEvent(pending, { ...page, mode: 'tail', cursor: 'expired' })
  expect(stale.view!.history).toBe(pending.view!.history)
  const overlap = historyEvent(pending, { ...page, cursor: 'more', next_cursor: undefined })
  expect(overlap.view!.history!.pages).toBe(loaded.view!.history!.pages)
  expect(overlap.view!.history!.next).toBeUndefined()
  expect(overlap.view!.history!.status).toBe('ready')
})

test('mobile pairing screen keeps invalid links offline', async ({ page }) => {
  await page.setViewportSize({ width: 360, height: 700 })
  const sockets: string[] = []
  page.on('websocket', (socket) => sockets.push(socket.url()))
  await openClient(page, site + '#connect=ws://host.invalid/ws%23' + 'A'.repeat(43))
  await expect(page.getByRole('alert')).toContainText('full pairing link')
  expect(page.url()).toBe(site)
  expect(sockets).toHaveLength(0)
  await page.getByLabel('Pairing link').fill('invalid')
  await page.getByRole('button', { name: 'Connect', exact: true }).click()
  await expect(page.getByRole('alert')).toContainText('full pairing link')
  expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBe(360)
  await page.getByText('How to connect').first().click()
  await expect(page.getByRole('dialog')).toBeVisible()
})

test('local preview exercises commands and sessions without pairing or retaining drafts', async ({ page }) => {
  const sockets: string[] = []
  page.on('websocket', (socket) => sockets.push(socket.url()))
  await page.setViewportSize({ width: 360, height: 720 })
  await openClient(page)
  const button = (name: string) => page.getByRole('button', { name, exact: true })
  const preview = button('Skip pairing · Preview')
  const field = page.getByLabel('Terminal input')
  await preview.click()
  await expect(page.getByText('Local preview', { exact: true })).toBeVisible()
  await expect(button('/sessions')).toContainText('Check the mobile command menu')
  await button('2 tools').click()
  await expect(page.locator('.tool')).toHaveCount(2)
  await field.pressSequentially('/new')
  await field.press('Enter')
  await expect(page.getByText('What are we working on?')).toBeVisible()
  await field.pressSequentially('Only in this tab')
  await button('Send').click()
  await expect(page.getByRole('article', { name: 'You' })).toContainText('Only in this tab')
  await button('Model').click()
  const picker = page.locator('.picker')
  await expect(picker).toHaveCSS('border-style', 'solid')
  await expect(picker).toHaveCSS('border-width', '1px')
  await expect(picker).toHaveCSS('border-radius', '14px')
  await button('Sol').click()
  await expect(button('Model')).toHaveText('Sol')
  await button('Agent').click()
  await expect(page.locator('.draft')).toHaveText('agent')
  await field.press('Enter')
  await button('Plan').click()
  await expect(button('Agent')).toHaveText('Plan')
  await button('Commands').click()
  await expect(picker).toHaveCSS('border-style', 'solid')
  await page.getByRole('button', { name: /^\/sessions/ }).click()
  const list = page.locator('.panel-body')
  const log = page.locator('.log')
  const mobile = (await list.boundingBox())!
  const transcript = (await log.boundingBox())!
  expect(mobile.y).toBeGreaterThanOrEqual(transcript.y + transcript.height)
  await page.setViewportSize({ width: 1280, height: 800 })
  const desktop = (await list.boundingBox())!
  expect(desktop.x + desktop.width).toBeLessThan((await log.boundingBox())!.x)
  await button('Keyboard shortcuts').click()
  await button('Open').click()
  await expect(page.getByText(/for a new line/)).toBeVisible()
  await field.pressSequentially('private draft')
  await page.evaluate(() => { location.hash = 'connect=wss://host.invalid/ws%23' + 'A'.repeat(43) })
  await expect(page).toHaveURL(site)
  await expect(page.locator('.draft')).toHaveText('private draft')
  await button('Exit preview').click()
  await preview.click()
  await expect(page.locator('.draft')).not.toContainText('private draft')
  await button('/sessions').click()
  await expect(list).not.toContainText('Only in this tab')
  expect(sockets).toEqual([])
  expect(await page.evaluate(() => [localStorage.length, sessionStorage.length])).toEqual([0, 0])
})

let hostPath: string

test.beforeAll(async ({}, info) => {
  // NOTE: A cold native Go build can exceed the first pairing test's timeout.
  info.setTimeout(180_000)
  const suffix = process.platform === 'win32' ? '.exe' : ''
  hostPath = join(info.project.outputDir, `host-${info.workerIndex}${suffix}`)
  await promisify(execFile)('go', ['build', '-o', hostPath, './tests/testdata/host.go'])
})

function startHost() {
  const host = spawn(hostPath, { stdio: ['pipe', 'pipe', 'inherit'] })
  const lines = createInterface({ input: host.stdout })[Symbol.asyncIterator]()
  const next = async () => JSON.parse((await lines.next()).value)
  let seq = 10
  function publish(kind: string, payload: object) {
    host.stdin.write(JSON.stringify({ kind, seq: seq++, payload }) + '\n')
  }
  return { next, publish, stop: () => host.stdin.end() }
}

test('a failed pairing clears the link and allows a fresh secure connection', async ({ page, context }) => {
  await context.grantPermissions(['local-network-access'], { origin: new URL(site).origin })
  const { next, publish, stop } = startHost()
  try {
    await openClient(page)
    const qr = Buffer.from(await next(), 'base64')
    await page.getByText('Scan QR').click()
    await page.getByLabel('Choose QR image').setInputFiles({ name: 'qr.png', mimeType: 'image/png', buffer: qr })
    const link = page.getByLabel('Pairing link')
    await expect(page.locator('.host')).toContainText('127.0.0.1:')
    await link.evaluate((input: HTMLInputElement) => {
      const token = input.value.slice(-43)
      input.value = input.value.slice(0, -43) + (token[0] === 'A' ? 'B' : 'A') + token.slice(1)
    })
    await page.getByRole('button', { name: 'Connect', exact: true }).click()
    await expect(page.getByRole('alert')).toContainText('Could not connect')
    await expect(link).toHaveValue('')
    await expect(page.getByLabel('Terminal input')).toHaveCount(0)
    await pair(page, qr, next)
    publish('snapshot', snapshot)
    await expect(page.getByLabel('Terminal input')).toBeVisible()
  } finally {
    stop()
  }
  await expect(page.getByRole('alert')).toContainText('Disconnected')
  await expect(page.getByLabel('Terminal input')).toHaveCount(0)
})

test('Pages client pairs with the Go controller and follows terminal state', async ({ page, context }) => {
  test.slow()
  await context.grantPermissions(['local-network-access'], { origin: new URL(site).origin })
  const { next, publish, stop } = startHost()
  try {
    await openClient(page, site + 'index.html')
    const qr = Buffer.from(await next(), 'base64')
    const sockets: string[] = []
    page.on('websocket', (socket) => sockets.push(socket.url()))
    async function scan() {
      await page.getByText('Scan QR').click()
      await page
        .getByLabel('Choose QR image')
        .setInputFiles({ name: 'pair.png', mimeType: 'image/png', buffer: qr })
      await expect(page.locator('.host')).toContainText('127.0.0.1:')
      expect(sockets).toHaveLength(0)
    }
    async function attached() {
      await expect(page.getByText('Connecting securely')).toBeVisible()
      expect(page.url() === site).toBe(true)
      await expect.poll(() => sockets.length).toBe(1)
      expect(sockets.every((url) => /^ws:\/\/127\.0\.0\.1:\d+\/ws$/.test(url))).toBeTruthy()
      expect(await next()).toBe('attached')
    }
    async function openQR() {
      await scan()
      // NOTE: Keep the decoded URL inside the browser, out of test logs.
      await page
        .getByLabel('Pairing link')
        .evaluate((input: HTMLInputElement) => location.assign(input.value))
      await attached()
    }
    await openQR()
    publish('snapshot', snapshot)
    await expect(page.getByText('Connected', { exact: true })).toBeVisible()
    const field = page.getByLabel('Terminal input')
    await test.step('only shell drafts offer Run instead of Send', async () => {
      const draft = { ...snapshot.editor, draft: 'pwd' }
      publish('key', { editor: { ...draft, shell_mode: true } })
      await expect(page.getByText('Host shell', { exact: true })).toBeVisible()
      await expect(page.getByRole('button', { name: 'Run', exact: true })).toBeVisible()
      await expect(page.getByRole('button', { name: 'Send', exact: true })).toHaveCount(0)
      publish('key', { editor: draft })
      await expect(page.getByRole('button', { name: 'Send', exact: true })).toBeVisible()
      await expect(page.getByText('Host shell', { exact: true })).toHaveCount(0)
      publish('key', { editor: snapshot.editor })
    })
    await test.step('completions keep the draft and insert or dismiss instead of sending', async () => {
      const popup = { ...screen, focus: 'dialog' }
      const agents = {
        id: 'completions',
        title: 'Agents',
        request_id: 'completions:1',
        selected: 1,
        options: [{ id: '1', label: 'general' }, { id: '0', label: 'explore' }],
      }
      const insert = page.getByRole('button', { name: 'Insert', exact: true })
      const submit = page.getByRole('button', { name: /^(Send|Run)$/ })
      publish('key', {
        screen: popup,
        panel: agents,
        editor: { ...snapshot.editor, draft: 'ask @', column: 5 },
      })
      await expect(page.locator('.draft')).toHaveText('ask @')
      await expect(field).toHaveAttribute('enterkeyhint', 'enter')
      await expect(page.locator('.chosen')).toHaveText('explore')
      await expect(submit).toHaveCount(0)
      await page.getByRole('button', { name: 'general' }).click()
      expect(await next()).toMatchObject({ kind: 'key', payload: { key: 'up' } })
      publish('key', { panel: { ...agents, selected: 0 } })
      await expect(page.locator('.chosen')).toHaveText('general')
      await insert.click()
      expect(await next()).toMatchObject({
        kind: 'key', payload: { key: 'enter', request_id: 'completions:1', option_id: '1' },
      })
      await expect(insert).toBeDisabled()
      await expect(page.getByRole('button', { name: 'Tab', exact: true })).toBeDisabled()
      publish('result', { screen: { ...popup, busy: true } })
      await expect(page.getByText('Working', { exact: true })).toBeVisible()
      await expect(insert).toBeDisabled()
      await field.evaluate((el) => {
        for (const key of ['Enter', 'Tab', 'y']) {
          el.dispatchEvent(new KeyboardEvent('keydown', { key, ctrlKey: key === 'y', bubbles: true }))
        }
        el.dispatchEvent(new InputEvent('beforeinput', { inputType: 'insertLineBreak', bubbles: true }))
      })
      publish('key', {
        screen,
        panel: snapshot.panel,
        editor: { ...snapshot.editor, draft: 'ask @general ', column: 13 },
      })
      await expect(page.getByRole('button', { name: 'Send', exact: true })).toBeVisible()

      publish('key', {
        screen: popup,
        editor: { ...snapshot.editor, shell_mode: true, draft: 'cat #z', column: 6 },
        panel: { id: 'completions', title: 'Files and resources', request_id: 'completions:2', selected: -1, text: 'No matches. Esc to dismiss.' },
      })
      await expect(page.locator('.draft')).toHaveText('cat #z')
      await expect(page.getByText('Host shell', { exact: true })).toBeVisible()
      await expect(submit).toHaveCount(0)
      await expect(insert).toBeDisabled()
      publish('result', {
        panel: {
          id: 'completions', title: 'Files and resources', request_id: 'completions:2', selected: 0, options: [{ id: '0', label: 'z.go' }],
        },
      })
      await expect(insert).toBeEnabled()
      await field.press('Enter')
      expect(await next()).toMatchObject({
        kind: 'key', payload: { key: 'enter', request_id: 'completions:2', option_id: '0' },
      })
      expect(await next()).toEqual({ kind: 'key_release', payload: { key: 'enter' } })
      await expect(insert).toBeDisabled()
      await page.getByRole('button', { name: 'Close panel' }).click()
      expect(await next()).toMatchObject({ kind: 'key', payload: { key: 'esc' } })
      publish('key', { screen, panel: snapshot.panel })
      await expect(page.getByRole('button', { name: 'Run', exact: true })).toBeVisible()
      publish('key', { editor: snapshot.editor })
    })
    await test.step('the host controls image support and pending attachments', async () => {
      const picker = page.getByLabel('Attach PNG')
      await expect(picker).toBeDisabled()
      await field.evaluate((el) => {
        const data = new DataTransfer()
        data.items.add(new File([], 'example.png', { type: 'image/png' }))
        el.dispatchEvent(new ClipboardEvent('paste', { clipboardData: data, bubbles: true }))
      })
      await expect(page.getByRole('alert')).toContainText('does not support images')
      publish('result', { screen: { ...screen, supports_images: true } })
      await expect(picker).toBeEnabled()
      await expect(page.getByRole('alert')).toHaveCount(0)
      publish('paste', {
        editor: { ...snapshot.editor, attachments: ['paste_1.png', 'note.txt'], attachment_count: 2 },
      })
      await expect(page.locator('.attachments')).toHaveText('Attachments (2): paste_1.png, note.txt')
      publish('result', { screen, editor: snapshot.editor })
      await expect(page.locator('.attachments')).toHaveCount(0)
    })
    await test.step('PNG reads preserve paste and picker order and block every submit path', async () => {
      const picker = page.getByLabel('Attach PNG')
      const send = page.getByRole('button', { name: 'Send', exact: true })
      const images = { ...screen, supports_images: true }
      publish('result', { screen: images })
      await expect(picker).toBeEnabled()
      const [first, second] = await page.evaluate(() => [1, 2].map((width) => {
        const canvas = document.createElement('canvas')
        canvas.width = width
        canvas.height = 1
        return canvas.toDataURL().split(',')[1]
      }))
      const file = { name: 'second.png', mimeType: 'image/png', buffer: Buffer.from(second, 'base64') }
      function holdRead() {
        return page.evaluateHandle(() => {
          const read = FileReader.prototype.readAsDataURL
          let resume: (fail: boolean) => void | Promise<void>
          FileReader.prototype.readAsDataURL = function (blob) {
            FileReader.prototype.readAsDataURL = read
            resume = (fail) => {
              if (fail) {
                this.dispatchEvent(new ProgressEvent('error'))
                return
              }
              return new Promise<void>((resolve) => {
                this.addEventListener('loadend', () => resolve(), { once: true })
                read.call(this, blob)
              })
            }
          }
          return (fail = false) => resume(fail)
        })
      }
      const held = await holdRead()
      await field.evaluate((el, png) => {
        const data = new DataTransfer()
        const bytes = Uint8Array.from(atob(png), (c) => c.charCodeAt(0))
        data.items.add(new File([bytes], 'first.png', { type: 'image/png' }))
        el.dispatchEvent(new ClipboardEvent('paste', { clipboardData: data, bubbles: true }))
        document.querySelector<HTMLButtonElement>('.composer .primary')!.click()
        el.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true }))
      }, first)
      await picker.setInputFiles(file)
      await expect(send).toBeDisabled()
      await field.press('Enter')
      await field.press('NumpadEnter')
      await field.evaluate((el) => {
        for (const inputType of ['insertLineBreak', 'insertParagraph'])
          el.dispatchEvent(new InputEvent('beforeinput', { inputType, bubbles: true, cancelable: true }))
      })
      publish('result', { screen: { ...images, busy: true }, panel: snapshot.panel })
      await expect(page.getByText('Working', { exact: true })).toBeVisible()
      await held.evaluate((resume) => resume())
      await send.click()
      for (const png of [first, second]) expect(await next()).toEqual({ kind: 'paste', payload: { png } })
      expect(await next()).toEqual({ kind: 'key', payload: { key: 'enter' } })

      const failed = await holdRead()
      await picker.setInputFiles(file)
      await failed.evaluate((resume) => resume(true))
      await expect(page.getByRole('alert')).toContainText('Could not read')
      await expect(send).toBeEnabled()

      const stale = await holdRead()
      await picker.setInputFiles(file)
      await expect(send).toBeDisabled()
      publish('key', { editor: { ...snapshot.editor, shell_mode: true } })
      await expect(page.getByRole('button', { name: 'Run', exact: true })).toBeEnabled()
      publish('key', { editor: snapshot.editor })
      await expect(send).toBeEnabled()
      await stale.evaluate((resume) => resume())
      await send.click()
      expect(await next()).toEqual({ kind: 'key', payload: { key: 'enter' } })
      publish('result', { screen })
      await expect(picker).toBeDisabled()
    })
    const typing = page.keyboard.type('/sandbox')
    let filter = ''
    for (const key of '/sandbox') {
      expect(await next()).toMatchObject({ kind: 'key', payload: { key } })
      if (key !== '/') filter += key
      publish('key', {
        screen: { ...screen, focus: 'dialog' },
        panel: {
          id: 'commands',
          title: 'Commands',
          request_id: 'panel:1',
          input: filter,
          cursor: filter.length,
          selected: 0,
          options: [{ id: 'sandbox', label: 'Enter Sandbox' }],
        },
      })
      expect(await next()).toMatchObject({ kind: 'key_release', payload: { key } })
    }
    await typing
    await expect(page.locator('.draft')).toHaveText('sandbox')
    await expect(field).toBeFocused()
    publish('result', { panel: snapshot.panel, screen })
    await expect(page.getByRole('button', { name: 'Send', exact: true })).toBeVisible()
    const options = Array.from({ length: 64 }, (_, i) => ({ id: `s${i}`, label: `Session ${i}` }))
    const sessions = { id: 'session', request_id: 'panel:2', title: 'Sessions', selected: 0, options }
    publish('application', { screen: { ...screen, focus: 'dialog' }, panel: sessions })
    await test.step('rapid selection changes wait for the host and keep only the last target', async () => {
      const enter = page.getByRole('button', { name: 'Enter', exact: true })
      await expect(page.locator('.hint')).toHaveText('Type to filter or use the arrow keys')
      for (const i of [1, 5, 2]) await page.getByText(`Session ${i}`, { exact: true }).click()
      expect(await next()).toMatchObject({ kind: 'key', payload: { key: 'down' } })
      await expect(enter).toBeDisabled()
      await field.press('Tab')
      await field.press('Control+y')
      publish('key', { panel: { ...sessions, selected: 1 } })
      expect(await next()).toMatchObject({ kind: 'key', payload: { key: 'down' } })
      await expect(enter).toBeDisabled()
      await field.press('Enter')
      publish('key', { panel: { ...sessions, selected: 2 } })
      await expect(page.locator('.chosen')).toHaveText('Session 2')
      await enter.click()
      expect(await next()).toEqual({ kind: 'key', payload: { key: 'enter', request_id: 'panel:2', option_id: 's2' } })
      publish('key', { panel: sessions })
      await expect(page.locator('.chosen')).toHaveText('Session 0')
    })
    await page.getByText('Session 63', { exact: true }).dblclick()
    for (let i = 1; i < options.length; i++) {
      expect(await next()).toMatchObject({ kind: 'key', payload: { key: 'down' } })
    }
    await test.step('Undo then Cancel blocks every confirmation until Cancel is echoed', async () => {
      const undo = {
        id: 'undo', title: 'Undo the last turn?', request_id: 'panel:3', selected: 1,
        options: [{ id: 'yes', label: 'Undo' }, { id: 'no', label: 'Cancel' }],
      }
      publish('application', { panel: undo })
      const enter = page.getByRole('button', { name: 'Enter', exact: true })
      await expect(page.locator('.chosen')).toHaveText('Cancel')
      await field.evaluate((el) => {
        const buttons = document.querySelectorAll<HTMLButtonElement>('.panel .option')
        buttons[0].click()
        buttons[1].click()
        document.querySelector<HTMLButtonElement>('.composer .primary')!.click()
        el.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true }))
        el.dispatchEvent(new InputEvent('beforeinput', { inputType: 'insertLineBreak', bubbles: true }))
      })
      expect(await next()).toMatchObject({ kind: 'key', payload: { key: 'left' } })
      await expect(enter).toBeDisabled()
      await field.press('NumpadEnter')
      await field.press('Space')
      publish('key', { panel: { ...undo, selected: 0 } })
      expect(await next()).toMatchObject({ kind: 'key', payload: { key: 'right' } })
      await expect(page.locator('.chosen')).toHaveText('Undo')
      await expect(enter).toBeDisabled()
      await page.getByRole('button', { name: 'Space', exact: true }).click()
      await field.press('Enter')
      publish('key', { panel: undo })
      await expect(page.locator('.chosen')).toHaveText('Cancel')
      await enter.click()
      expect(await next()).toEqual({ kind: 'key', payload: { key: 'enter', request_id: 'panel:3', option_id: 'no' } })

      await field.press('ArrowLeft')
      expect(await next()).toMatchObject({ kind: 'key', payload: { key: 'left' } })
      expect(await next()).toEqual({ kind: 'key_release', payload: { key: 'left' } })
      await expect(enter).toBeDisabled()
      await field.press('Enter')
      // NOTE: A lost echo permits a retry, not a blind confirmation.
      await page.getByRole('button', { name: 'Undo', exact: true }).click({ delay: 1100 })
      expect(await next()).toMatchObject({ kind: 'key', payload: { key: 'left' } })
      await expect(enter).toBeDisabled()
      publish('key', { panel: { ...undo, selected: 0 } })
      await expect(enter).toBeEnabled()
      await field.press('Space')
      expect(await next()).toMatchObject({ kind: 'key', payload: { key: 'space', request_id: 'panel:3', option_id: 'yes' } })
      expect(await next()).toEqual({ kind: 'key_release', payload: { key: 'space' } })
    })
    await test.step('question submissions carry the displayed page and choice, never the editor draft', async () => {
      const question = { id: 'question', request_id: 'panel:4', title: 'Question 1/2', selected: -1, input: 'yes', cursor: 3 }
      const focus = { ...screen, focus: 'question' }
      publish('application', { screen: focus, panel: question, editor: { ...snapshot.editor, draft: 'unsent' } })
      await expect(page.locator('.draft')).toHaveText('yes')
      await field.evaluate((el) => {
        el.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true }))
        document.querySelector<HTMLButtonElement>('.composer .primary')!.click()
        el.dispatchEvent(new InputEvent('beforeinput', { inputType: 'insertParagraph', bubbles: true, cancelable: true }))
      })
      expect(await next()).toEqual({ kind: 'key', payload: { key: 'enter', request_id: 'panel:4' } })
      const choices = {
        id: 'question', request_id: 'panel:5', title: 'Question 2/2', selected: 1,
        options: [{ id: 'yes', label: 'Yes' }, { id: 'no', label: 'No' }],
      }
      publish('key', { panel: choices })
      await expect(page.locator('.chosen')).toHaveText('No')
      await field.press('y')
      expect(await next()).toMatchObject({ kind: 'key', payload: { key: 'y', request_id: 'panel:5', option_id: 'no' } })
      expect(await next()).toEqual({ kind: 'key_release', payload: { key: 'y' } })
      publish('key', { panel: { ...choices, request_id: 'panel:6', title: 'Confirm', selected: 0 } })
      await expect(page.locator('.chosen')).toHaveText('Yes')
      await field.press('Tab')
      expect(await next()).toEqual({ kind: 'key', payload: { key: 'tab' } })
      expect(await next()).toEqual({ kind: 'key_release', payload: { key: 'tab' } })
      publish('key', { screen: { ...screen, focus: 'chat' } })
      await expect(page.locator('.panel')).toHaveCount(0)
      await page.getByRole('button', { name: 'Tab', exact: true }).click()
      expect(await next()).toEqual({ kind: 'key', payload: { key: 'tab' } })
      publish('key', { screen: focus, panel: { ...choices, request_id: 'panel:7', title: 'Confirm', selected: 0 } })
      await expect(page.locator('.chosen')).toHaveText('Yes')
      await field.evaluate((el) => el.dispatchEvent(new InputEvent('beforeinput', { inputType: 'insertParagraph', bubbles: true })))
      expect(await next()).toEqual({ kind: 'key', payload: { key: 'enter', request_id: 'panel:7', option_id: 'yes' } })

      const multi = {
        id: 'question', request_id: 'panel:8', title: 'Pick colors', selected: 0,
        options: [{ id: 'red', label: 'Red' }, { id: 'blue', label: 'Blue' }, { id: ':custom', label: 'Other' }],
      }
      publish('application', { panel: multi })
      await page.getByRole('button', { name: 'Blue', exact: true }).click()
      await field.press('Space')
      expect(await next()).toMatchObject({ kind: 'key', payload: { key: 'down' } })
      publish('key', { panel: { ...multi, selected: 1 } })
      await expect(page.locator('.chosen')).toHaveText('Blue')
      await page.getByRole('button', { name: 'Space', exact: true }).click()
      expect(await next()).toEqual({ kind: 'key', payload: { key: 'space', request_id: 'panel:8', option_id: 'blue' } })
      publish('motion', { panel: { ...multi, selected: 2, fields: [{ label: 'Other', value: '', focused: true, cursor: 0 }] } })
      await expect(page.locator('.chosen')).toHaveText('Other')
      await field.press('1')
      expect(await next()).toEqual({ kind: 'key', payload: { key: '1', text: '1' } })
      expect(await next()).toEqual({ kind: 'key_release', payload: { key: '1' } })
      await field.press('NumpadEnter')
      expect(await next()).toEqual({ kind: 'key', payload: { key: 'kpenter', request_id: 'panel:8', option_id: ':custom' } })
      expect(await next()).toEqual({ kind: 'key_release', payload: { key: 'kpenter' } })
    })
    publish('result', { panel: snapshot.panel, screen, editor: snapshot.editor })
    await expect(page.getByRole('button', { name: 'Send', exact: true })).toBeVisible()
    await field.press('a')
    expect(await next()).toMatchObject({ kind: 'key', payload: { key: 'a', text: 'a' } })
    expect(await next()).toMatchObject({ kind: 'key_release', payload: { key: 'a' } })
    await field.focus()
    for (const text of ['你好', '!pwd', 'enter', 'ctrl+v']) {
      await page.keyboard.insertText(text)
      expect(await next()).toMatchObject({ kind: 'key', payload: { key: 'extended', text } })
    }
    await test.step('opening and closing completions preserves draft composition', async () => {
      const start = () => field.evaluate((el) => {
        el.dispatchEvent(new CompositionEvent('compositionstart', { bubbles: true }))
        el.dispatchEvent(new CompositionEvent('compositionupdate', { data: 'wen', bubbles: true }))
      })
      const commit = async () => {
        await expect(page.locator('.composing')).toHaveText('wen')
        await field.evaluate((el) => {
          el.dispatchEvent(new CompositionEvent('compositionend', { data: '文档', bubbles: true }))
        })
        expect(await next()).toEqual({ kind: 'key', payload: { key: 'extended', text: '文档' } })
      }
      await start()
      publish('key', {
        screen: { ...screen, focus: 'dialog' },
        panel: { id: 'completions', request_id: 'completions:3', title: 'Files', selected: -1 },
      })
      await expect(page.getByRole('heading', { name: 'Files' })).toBeVisible()
      await commit()
      await start()
      publish('key', { screen, panel: snapshot.panel })
      await expect(page.getByRole('button', { name: 'Send', exact: true })).toBeVisible()
      await commit()
    })
    await test.step('single-character IME commits stay literal without changing plain input', async () => {
      for (const text of ['!', '/', '好']) {
        await field.evaluate((el, data) => {
          el.dispatchEvent(new CompositionEvent('compositionstart', { bubbles: true }))
          el.dispatchEvent(new CompositionEvent('compositionend', { data, bubbles: true }))
        }, text)
        expect(await next()).toEqual({ kind: 'key', payload: { key: 'extended', text } })
        await page.keyboard.insertText(text)
        expect(await next()).toEqual({ kind: 'key', payload: { key: text, text } })
      }
    })
    await test.step('a long IME commit stays literal even when its last chunk is a single key', async () => {
      const chunk = '!' + '界'.repeat(341)
      await field.evaluate((el, data) => {
        el.dispatchEvent(new CompositionEvent('compositionstart', { bubbles: true }))
        el.dispatchEvent(new CompositionEvent('compositionend', { data, bubbles: true }))
      }, chunk + '/')
      for (const text of [chunk, '/']) {
        expect(await next()).toEqual({ kind: 'key', payload: { key: 'extended', text } })
      }
    })
    await field.evaluate((el) => {
      const data = new DataTransfer()
      data.setData('text/plain', 'X'.repeat(80000))
      el.dispatchEvent(new ClipboardEvent('paste', { clipboardData: data, bubbles: true }))
    })
    expect((await next()).payload.text.length).toBe(80000)
    await page.getByText('manual').click()
    expect(await next()).toMatchObject({ kind: 'key', payload: { key: 'tab', shift: true } })
    const menu = page.getByRole('button', { name: 'Actions' })
    await menu.click()
    await page.keyboard.press('Tab')
    await page.keyboard.press('Escape')
    await expect(page.getByRole('dialog')).toBeHidden()
    await expect(field).toBeFocused()
    await menu.click()
    await page.getByRole('button', { name: /Sessions/ }).click()
    expect(await next()).toMatchObject({ kind: 'key', payload: { key: 's', ctrl: true } })
    await field.evaluate((el) => {
      el.dispatchEvent(new CompositionEvent('compositionstart', { bubbles: true }))
      el.dispatchEvent(new CompositionEvent('compositionupdate', { data: 'ni', bubbles: true }))
    })
    await expect(page.locator('.composing')).toHaveText('ni')
    const chatScreen = { ...screen, page: 'chat', session_id: 'new' }
    const command = `echo '<b>literal</b>'\nprintf '%s' '${'x'.repeat(180)}'`
    publish('session', {
      screen: chatScreen,
      editor: { ...snapshot.editor, draft: 'local draft', column: 5 },
      viewport: {
        ...snapshot.viewport,
        ids: ['a', 'b', 'c', 'd', 'preview', 'running', 'bash', 'shell'],
        items: [
          { id: 'a', role: 'user', text: 'Hello' },
          { id: 'b', role: 'assistant', text: '**Reply** ![hidden](https://example.invalid/tracker)' },
          { id: 'c', role: 'user', text: 'A'.repeat(32000) },
          { id: 'd', role: 'user', text: 'B'.repeat(32000) + 'C'.repeat(2000) },
          { id: 'preview', role: 'tool', tool: 'Bash', status: 'awaiting_permission', text: 'git status' },
          { id: 'running', role: 'tool', tool: 'Bash', status: 'running', text: 'git diff' },
          { id: 'bash', role: 'tool', tool: 'Bash', status: 'success', text: command, input_rewritten: true },
          { id: 'shell', role: 'tool', tool: 'shell', status: 'success', text: 'pwd' },
        ],
      },
    })
    await expect(page.locator('article strong')).toHaveText('Reply')
    await expect(page.locator('article img')).toHaveCount(0)
    await test.step('pending approval keeps its group open and shows commands literally', async () => {
      await expect(page.getByRole('button', { name: '4 tools' })).toHaveAttribute('aria-expanded', 'true')
      for (const id of ['preview', 'running']) {
        const preview = page.locator(`[data-id="${id}"]`)
        await expect(preview.locator('code')).toHaveText(id === 'preview' ? 'git status' : 'git diff')
        await expect(preview).toContainText('Original model request:')
        await expect(preview).not.toContainText('A hook changed')
      }
      await expect(page.locator('[data-id="shell"]')).not.toContainText('Original model request:')
      const bash = page.locator('[data-id="bash"] code')
      await expect(page.locator('[data-id="bash"]')).toContainText('A hook changed the input. Original command:')
      await expect(bash).toBeVisible()
      expect(await bash.textContent()).toBe(command)
      await expect(bash).toHaveCSS('white-space', 'pre-wrap')
      expect(await bash.evaluate((el) => el.scrollWidth <= el.clientWidth)).toBe(true)
      await expect(page.locator('[data-id="shell"] code')).toHaveText('pwd')
    })
    await test.step('ignore an old composition after changing sessions and accept a new one', async () => {
      await expect(page.locator('.draft')).toHaveText('local draft')
      await field.evaluate(commitComposition, '你')
      await field.evaluate((el) => {
        el.dispatchEvent(new CompositionEvent('compositionend', { data: '你', bubbles: true }))
        el.dispatchEvent(new CompositionEvent('compositionstart', { bubbles: true }))
        el.dispatchEvent(new CompositionEvent('compositionend', { data: '好', bubbles: true }))
      })
      expect(await next()).toEqual({ kind: 'key', payload: { key: 'extended', text: '好' } })
    })
    await test.step('Follow latest restores local scrolling even if the terminal is at the bottom', async () => {
      publish('key', { screen: { ...chatScreen, focus: 'chat' } })
      const follow = page.getByTitle('Follow latest')
      await expect(follow).toBeVisible()
      const log = page.locator('.log')
      const remaining = () => log.evaluate((el) => el.scrollHeight - el.scrollTop - el.clientHeight)
      await expect.poll(remaining).toBeLessThan(4)
      await log.evaluate(
        (el) =>
          new Promise<void>((resolve) => {
            el.addEventListener('scroll', () => resolve(), { once: true })
            el.scrollTop = 0
          }),
      )
      expect(await remaining()).toBeGreaterThan(100)
      await follow.click()
      expect(await next()).toMatchObject({ kind: 'key', payload: { key: 'end', ctrl: true } })
      await expect.poll(remaining).toBeLessThan(4)
      publish('message', {
        viewport: {
          ...snapshot.viewport,
          ids: ['c', 'd', 'e'],
          items: [{ id: 'e', role: 'user', text: 'Latest' }],
        },
      })
      await expect(page.getByText('Latest', { exact: true })).toBeInViewport()
      await expect.poll(remaining).toBeLessThan(4)
    })
    await page.getByLabel('Scroll terminal up').click()
    expect(await next()).toMatchObject({ kind: 'wheel', payload: { x: 48, y: 15, button: 'up' } })
    const approval = {
      id: 'permissions',
      title: 'Permission: Bash',
      request_id: 'test',
      selected: 0,
      text: `Check output\n\nWorking directory: /work/project\nCommand:\n${command}`,
      options: [
        { id: 'allow', label: 'Allow' },
        { id: 'allow_session', label: 'Allow for Session' },
        { id: 'deny', label: 'Deny' },
        { id: 'deny_with_reason', label: 'Reason' },
      ],
    }
    publish('application', { screen: { ...chatScreen, focus: 'dialog' }, panel: approval })
    await page.setViewportSize({ width: 375, height: 720 })
    const preview = page.locator('.panel-body .plain')
    await expect(preview).toBeInViewport()
    expect(await preview.textContent()).toBe(approval.text)
    expect(await preview.evaluate((el) => el.scrollWidth <= el.clientWidth)).toBe(true)
    await test.step('retry ignored permission moves without confirming the previous choice', async () => {
      const deny = page.getByText('Deny', { exact: true })
      const enter = page.getByRole('button', { name: 'Enter', exact: true })
      async function chooseDeny() {
        await deny.click()
        for (const option_id of ['allow', 'allow_session']) {
          expect(await next()).toMatchObject({
            kind: 'key', payload: { key: 'right', request_id: 'test', option_id },
          })
        }
      }
      await chooseDeny()
      publish('key', { input: { key: 'right' } })
      await expect(enter).toBeDisabled()
      await expect(page.locator('.chosen')).toHaveText('Allow')
      await field.press('Enter')
      await field.press('Control+y')
      await chooseDeny()
      publish('key', { panel: { ...approval, selected: 1 } })
      await expect(page.locator('.chosen')).toHaveText('Allow for Session')
      await expect(enter).toBeDisabled()
      publish('key', { panel: { ...approval, selected: 2 } })
      await expect(page.locator('.chosen')).toHaveText('Deny')
      await expect(enter).toBeEnabled()
      await enter.click()
      expect(await next()).toMatchObject({
        kind: 'key', payload: { key: 'enter', request_id: 'test', option_id: 'deny' },
      })
    })
    await test.step('the denial editor binds the request without a selected option', async () => {
      publish('key', {
        panel: {
          id: 'permissions', title: 'Deny with reason: Bash', request_id: 'test', selected: -1,
          fields: [{ label: 'Reason', value: '', cursor: 0, focused: true }],
        },
      })
      await expect(page.getByText('Deny with reason: Bash')).toBeVisible()
      await page.keyboard.insertText('not yet')
      expect(await next()).toEqual({
        kind: 'key', payload: { key: 'extended', text: 'not yet', request_id: 'test' },
      })
      await page.getByRole('button', { name: 'Enter', exact: true }).click()
      expect(await next()).toEqual({ kind: 'key', payload: { key: 'enter', request_id: 'test' } })
    })
    await field.evaluate((el) => {
      for (let i = 0; i < 52; i++)
        el.dispatchEvent(new KeyboardEvent('keydown', { key: 'ArrowDown', bubbles: true }))
    })
    publish('pause', { paused: true })
    await expect(page.getByText('Sharing paused')).toBeVisible()
    await expect(field).toHaveCount(0)
    await expect(page.getByText('Permission: Bash')).toHaveCount(0)
    publish('snapshot', snapshot)
    await expect(field).toBeVisible()
    await expect(page.locator('article')).toHaveCount(0)
    await field.press('z')
    let received = 0
    while (true) {
      const input = await next()
      if (input.payload.key === 'z') break
      expect(input.payload.key).toBe('down')
      received++
    }
    expect(received).toBeLessThan(52)
    expect(await next()).toMatchObject({ kind: 'key_release', payload: { key: 'z' } })
    await page.getByLabel('Disconnect').click()
    await expect(page.getByLabel('Pairing link')).toHaveValue('')
    sockets.length = 0
    await scan()
    await page.getByRole('button', { name: 'Connect', exact: true }).click()
    await attached()
    publish('snapshot', { paused: true })
    await expect(page.getByText('Sharing paused')).toBeVisible()
    await page.getByLabel('Disconnect').click()
    sockets.length = 0
    // NOTE: Opening the same link on the client page changes only the fragment.
    await openQR()
    publish('snapshot', snapshot)
    await expect(page.getByText('Connected', { exact: true })).toBeVisible()
    await page.getByLabel('Disconnect').click()
    expect(await page.evaluate(() => [localStorage.length, sessionStorage.length])).toEqual([0, 0])
  } finally {
    stop()
  }
})

async function pair(page: Page, qr: Buffer, next: () => Promise<unknown>) {
  await page.getByText('Scan QR').click()
  await page
    .getByLabel('Choose QR image')
    .setInputFiles({ name: 'qr.png', mimeType: 'image/png', buffer: qr })
  await page.getByRole('button', { name: 'Connect', exact: true }).click()
  expect(await next()).toBe('attached')
}

function commitComposition(el: HTMLTextAreaElement, data: string) {
  el.value += data
  const event = new InputEvent('input', { data, bubbles: true })
  // NOTE: Chromium's constructor drops WebKit's final composition input type.
  Object.defineProperty(event, 'inputType', { value: 'insertFromComposition' })
  el.dispatchEvent(event)
}

test.describe('mobile keyboard', () => {
  test.use({ isMobile: true, hasTouch: true, viewport: { width: 360, height: 720 } })

  test('the session title and host escape actions stay visible while reading old history', async ({ page, context }) => {
    await context.grantPermissions(['local-network-access'], { origin: new URL(site).origin })
    await openClient(page)
    const { next, publish, stop } = startHost()
    const button = (name: string) => page.getByRole('button', { name, exact: true })
    const link = button('/sessions')
    const status = page.getByRole('group', { name: 'Turn status' })
    const active = { ...screen, page: 'chat', session_id: 'current', busy: true, history_cursor: 'history' }
    const items = Array.from({ length: 24 }, (_, i) => ({ id: String(i), role: 'user', text: `Prompt ${i}` }))
    try {
      const qr = Buffer.from(await next(), 'base64')
      await pair(page, qr, next)
      publish('snapshot', { ...snapshot, screen: active })
      expect(await next()).toEqual({ kind: 'history', payload: { history_cursor: 'history' } })
      publish('history', { history: { mode: 'tail', cursor: 'history', ids: items.map((i) => i.id), items } })
      await expect(link).toContainText('Prompt 0')
      await expect(status).toHaveCount(0)
      await button('Actions').tap()
      await expect(button('Session details Ctrl D')).toHaveCount(0)
      await button('Close actions').tap()
      const first = page.locator('.log').getByText('Prompt 0', { exact: true })
      await page.locator('.log').evaluate((el) => { el.scrollTop = 0 })
      await expect(button('Follow latest')).toBeVisible()
      const title = 'Session title ' + 'long'.repeat(40)
      publish('result', { session_title: title })
      await expect(link).toHaveAccessibleDescription(title)
      await expect(link).toContainText(title)
      publish('result', {
        turn: { usage: '38%', cost: '$0.21', elapsed: '1m 02s', queued: 2, todos_done: 1, todos_total: 3, escape: 'stop' },
      })
      await expect(status).toContainText('38% · $0.21 · 1m 02s · 2 queued · 1/3 todos')
      await expect(button('Stop')).toBeInViewport({ ratio: 1 })
      await button('Stop').tap()
      expect(await next()).toEqual({ kind: 'key', payload: { key: 'esc' } })
      await expect(button('Stop')).toBeVisible()
      publish('key', { turn: { elapsed: '1m 03s', escape: 'confirm' } })
      await expect(status).not.toContainText('$0.21')
      await expect(button('Press again to cancel')).toBeInViewport({ ratio: 1 })
      publish('result', { notice: { level: 'info', text: 'Saving', pending: true } })
      await expect(page.getByRole('status').filter({ hasText: 'Saving' })).toBeVisible()
      await expect(page.getByRole('img', { name: 'Pending' })).toBeVisible()
      await button('Press again to cancel').tap()
      expect(await next()).toEqual({ kind: 'key', payload: { key: 'esc' } })
      publish('key', { screen: { ...active, busy: false }, turn: { escape: 'restore', queued: 2 } })
      const restore = button('Restore queued prompts to editor')
      await expect(restore).toBeInViewport({ ratio: 1 })
      await expect(first).toBeInViewport()
      for (const selector of ['.stage', '.session-link', '.composer']) {
        expect(await page.locator(selector).evaluate((el) => el.scrollWidth <= el.clientWidth)).toBe(true)
      }
      await restore.tap()
      expect(await next()).toEqual({ kind: 'key', payload: { key: 'esc' } })
      await link.tap()
      expect(await next()).toEqual({ kind: 'key', payload: { key: 's', ctrl: true } })
      publish('key', { turn: {}, notice: {}, session_title: '' })
      await expect(link).toContainText('Prompt 0')
      await expect(status).toHaveCount(0)
      await expect(page.getByText('Saving')).toHaveCount(0)
      publish('result', { session_title: 'Private', notice: { text: 'Saved' }, turn: { escape: 'stop' } })
      await expect(link).toContainText('Private')
      await button('Disconnect').tap()
      await pair(page, qr, next)
      publish('snapshot', snapshot)
      await expect(link).toContainText('Sessions')
      await expect(page.getByText('Saved')).toHaveCount(0)
      await expect(status).toHaveCount(0)
    } finally {
      stop()
    }
  })

  test('session details follow Ctrl D without replacing the chat, editor or real dialogs', async ({ page, context }) => {
    await context.grantPermissions(['local-network-access'], { origin: new URL(site).origin })
    await openClient(page)
    const { next, publish, stop } = startHost()
    const button = (name: string) => page.getByRole('button', { name, exact: true })
    const details = page.getByRole('complementary', { name: 'Session details' })
    const field = page.getByLabel('Terminal input')
    const toggle = { kind: 'key', payload: { key: 'd', ctrl: true } }
    const active = {
      ...screen, page: 'chat', session_id: 'current', agent_name: 'Coder', model_name: 'Sol',
      model_provider: 'Local', model_variant: 'fast', model_notice: 'Model changed',
    }
    try {
      await pair(page, Buffer.from(await next(), 'base64'), next)
      publish('snapshot', { ...snapshot, details: { open: false } })
      await button('Actions').tap()
      await expect(button('Session details Ctrl D')).toHaveCount(0)
      await button('Close actions').tap()
      publish('session', {
        ...snapshot, screen: active, details: { open: false }, session_title: 'Draft review',
        editor: { ...snapshot.editor, draft: 'Retained draft', column: 14 },
      })
      await expect(page.locator('.draft')).toHaveText('Retained draft')
      const log = await page.locator('.log').elementHandle()
      const input = await field.elementHandle()
      await button('Actions').tap()
      await button('Session details Ctrl D').tap()
      expect(await next()).toEqual(toggle)
      await expect(details).toHaveCount(0)
      publish('key', {
        details: {
          open: true, project: '/workspace/' + 'repo'.repeat(50), version: 'v1.5',
          todos: [{ text: 'Inspect files', status: 'completed' }], todos_total: 6,
          files: [{ path: 'main.go', added: 12, removed: 4 }], files_total: 7,
          lsp: [{ name: 'gopls', state: 'ready', errors: 3, warnings: 2 }], lsp_total: 2,
          mcp: [{ name: 'Tools', state: 'running', tools: 4, prompts: 5, resources: 6 }], mcp_total: 3,
          skills: [{ name: 'setup', state: 'loaded' }], skills_total: 9,
        },
      })
      await expect(details).toBeVisible()
      await expect(page.getByRole('dialog')).toHaveCount(0)
      for (const text of [
        '/workspace/', 'v1.5', 'Model: Sol · Local · fast', 'Todos (6)', 'Inspect files', 'completed',
        'Files (7)', 'main.go', '+12 -4', 'LSP (2)', 'gopls · ready', 'Errors: 3 · Warnings: 2',
        'MCP (3)', 'Tools · running', 'Tools: 4 · Prompts: 5 · Resources: 6', 'Skills (9)', 'setup', 'loaded',
      ]) await expect(details).toContainText(text)
      expect(await details.evaluate((el) => el.scrollHeight > el.clientHeight)).toBe(true)
      expect(await details.evaluate((el) => el.scrollWidth <= el.clientWidth)).toBe(true)
      await details.getByText('Showing 1 of 9').scrollIntoViewIfNeeded()
      await expect(button('Close session details')).toBeInViewport()
      await expect(button('Send')).toBeInViewport({ ratio: 1 })
      await field.press('Escape')
      expect(await next()).toEqual({ kind: 'key', payload: { key: 'esc' } })
      expect(await next()).toEqual({ kind: 'key_release', payload: { key: 'esc' } })
      await expect(details).toBeVisible()
      for (const size of [{ width: 720, height: 360 }, { width: 1280, height: 800 }]) {
        await page.setViewportSize(size)
        await expect(button('/sessions')).toBeInViewport()
        await expect(button('Send')).toBeInViewport({ ratio: 1 })
        const chat = (await page.locator('.log').boundingBox())!
        expect((await details.boundingBox())!.x).toBeGreaterThanOrEqual(chat.x + chat.width)
      }
      publish('key', {
        screen: { ...active, focus: 'dialog' },
        panel: {
          id: 'models', title: 'Switch model', request_id: 'catalog', selected: 0,
          options: [{ id: 'sol', label: 'Sol' }],
        },
        notice: { level: 'error', text: 'Could not generate title' },
      })
      const dialog = page.getByRole('dialog', { name: 'Switch model' })
      await expect(dialog.getByRole('alert')).toHaveText('Could not generate title')
      await expect(dialog.getByRole('status')).toHaveText('Model changed')
      await expect(details).not.toBeVisible()
      await expect(button('Actions')).toBeDisabled()
      publish('result', { notice: { level: 'success', text: 'Title generated' } })
      await expect(dialog.getByRole('status').filter({ hasText: 'Title generated' })).toBeVisible()
      await button('Close panel').tap()
      expect(await next()).toEqual({ kind: 'key', payload: { key: 'esc' } })
      publish('key', { screen: active, panel: snapshot.panel })
      await expect(details).toBeVisible()
      await button('Close session details').tap()
      expect(await next()).toEqual(toggle)
      await expect(details).toBeVisible()
      publish('key', { details: { open: false } })
      await expect(details).not.toBeVisible()
      await expect(page.locator('.draft')).toHaveText('Retained draft')
      expect(await input!.evaluate((el) => el.isConnected)).toBe(true)
      expect(await log!.evaluate((el) => el.isConnected)).toBe(true)
      await field.press('Control+d')
      expect(await next()).toEqual(toggle)
      expect(await next()).toMatchObject({ kind: 'key_release', payload: { key: 'd' } })
    } finally {
      stop()
    }
  })

  test('unavailable commands stay navigable and argument forms submit only the active request', async ({ page, context }) => {
    await context.grantPermissions(['local-network-access'], { origin: new URL(site).origin })
    await openClient(page)
    const { next, publish, stop } = startHost()
    const button = (name: string) => page.getByRole('button', { name, exact: true })
    const enter = button('Enter')
    const field = page.getByLabel('Terminal input')
    const dialog = page.getByRole('dialog')
    const commands = {
      id: 'commands', title: 'Commands', request_id: 'commands', selected: 0,
      options: [
        { id: 'one', label: 'First command' },
        { id: 'two', label: 'Other command', unavailable_reason: 'Only available on the host' },
        { id: 'three', label: 'Ask Side Question' },
      ],
    }
    const question = {
      id: 'arguments', title: 'Ask Side Question', request_id: 'ask:1', selected: -1,
      text: 'Ask without interrupting the current turn.', input: '', cursor: 0,
      fields: [{ label: 'Question', focused: true, value: '', cursor: 0 }],
    }
    try {
      await pair(page, Buffer.from(await next(), 'base64'), next)
      publish('snapshot', { ...snapshot, screen: { ...screen, focus: 'dialog' }, panel: commands })
      const row = page.getByRole('button', { name: /Other command Only available on the host/ })
      await row.tap()
      expect(await next()).toEqual({ kind: 'key', payload: { key: 'down' } })
      await expect(enter).toBeDisabled()
      await field.press('Enter')
      publish('key', { panel: { ...commands, selected: 1 } })
      await expect(row).toHaveAttribute('aria-current', 'true')
      await expect(enter).toBeDisabled()
      for (const key of ['Enter', 'NumpadEnter', 'Control+y']) await field.press(key)
      await field.evaluate((el) => {
        el.dispatchEvent(new InputEvent('beforeinput', { inputType: 'insertLineBreak', bubbles: true }))
      })
      await field.press('ArrowDown')
      expect(await next()).toEqual({ kind: 'key', payload: { key: 'down' } })
      expect(await next()).toEqual({ kind: 'key_release', payload: { key: 'down' } })
      publish('key', { panel: { ...commands, selected: 2 } })
      await enter.tap()
      expect(await next()).toEqual({
        kind: 'key', payload: { key: 'enter', request_id: 'commands', option_id: 'three' },
      })
      publish('key', { panel: question })
      await expect(dialog).toHaveAccessibleName(question.title)
      await expect(dialog).toContainText(question.text)
      await expect(field).toHaveAccessibleName(/Question/)
      await expect(dialog.getByText('Question', { exact: true })).toHaveCount(1)
      await expect(dialog).not.toContainText(/filter|No matches/i)
      await field.press('Enter')
      expect(await next()).toEqual({ kind: 'key', payload: { key: 'enter', request_id: 'ask:1' } })
      expect(await next()).toEqual({ kind: 'key_release', payload: { key: 'enter' } })
      publish('key', { panel: { ...question, text: 'Question is required.' } })
      await expect(dialog).toContainText('Question is required.')
      await field.tap()
      const ime = await context.newCDPSession(page)
      await ime.send('Input.imeSetComposition', { text: 'なぜ', selectionStart: 2, selectionEnd: 2 })
      await expect(page.locator('.composing')).toHaveText('なぜ')
      publish('result', { notice: { level: 'warning', text: 'Still working' } })
      await expect(dialog.getByRole('alert')).toHaveText('Still working')
      await enter.tap()
      expect(await next()).toEqual({ kind: 'key', payload: { key: 'extended', text: 'なぜ' } })
      expect(await next()).toEqual({ kind: 'key', payload: { key: 'enter', request_id: 'ask:1' } })
      const prompt = {
        ...question, title: 'Generate Session Title', text: 'Optional guidance for the title.', request_id: 'generate:2',
        fields: [{ label: 'Prompt', focused: true, value: '', cursor: 0 }],
      }
      const input = '𐐀 Review'
      publish('key', {
        panel: { ...prompt, input, cursor: 1, fields: [{ ...prompt.fields[0], value: input, cursor: 1 }] }, notice: {},
      })
      await expect(dialog).toHaveAccessibleName(prompt.title)
      await expect(dialog.getByText('Prompt', { exact: true })).toHaveCount(1)
      await expect(dialog).not.toContainText(/filter|No matches/i)
      await expect(page.locator('.draft')).toHaveText(input)
      expect(await page.locator('.draft').evaluate((el) => el.firstChild?.textContent)).toBe('𐐀')
      expect((await dialog.textContent())!.split(input)).toHaveLength(2)
      publish('key', { panel: prompt })
      await expect(page.locator('.draft')).toHaveText('')
      await expect(enter).toBeEnabled()
      await enter.tap()
      expect(await next()).toEqual({ kind: 'key', payload: { key: 'enter', request_id: 'generate:2' } })
      await button('Close panel').tap()
      expect(await next()).toEqual({ kind: 'key', payload: { key: 'esc' } })
    } finally {
      stop()
    }
  })

  test('settings confirm the highlighted row, not the current setting', async ({ page, context }) => {
    await context.grantPermissions(['local-network-access'], { origin: new URL(site).origin })
    await openClient(page)
    const { next, publish, stop } = startHost()
    const dialog = page.getByRole('dialog')
    const enter = dialog.getByRole('button', { name: 'Enter', exact: true })
    try {
      await pair(page, Buffer.from(await next(), 'base64'), next)
      for (const [id, title, current, choice] of [
        ['notifications', 'Notification Style', 'Auto', 'Bell'],
        ['data-masking', 'Select Data Masking Mode', 'Inherit', 'Force on'],
      ]) {
        const panel = {
          id, title, selected: 0, cursor: 0, request_id: `panel:${id}`, text: 'Setting on the host',
          options: [{ id: 'current', label: current, selected: true }, { id: 'other', label: choice }],
        }
        publish('snapshot', { ...snapshot, screen: { ...screen, focus: 'dialog' }, panel })
        await expect(dialog).toHaveAccessibleName(title)
        const row = dialog.getByRole('button', { name: choice })
        await row.tap()
        expect(await next()).toEqual({ kind: 'key', payload: { key: 'down' } })
        await expect(enter).toBeDisabled()
        publish('key', { panel: { ...panel, selected: 1 } })
        await expect(row).toHaveAttribute('aria-current', 'true')
        await expect(dialog.getByRole('button', { name: new RegExp(current) }).getByLabel('Selected')).toBeVisible()
        await enter.tap()
        expect(await next()).toEqual({ kind: 'key', payload: { key: 'enter', request_id: panel.request_id, option_id: 'other' } })
        publish('key', { panel: { ...panel, input: 'x', selected: -1, options: [] } })
        await expect(dialog.getByText('No matches')).toBeVisible()
        await expect(enter).toBeDisabled()
      }
    } finally {
      stop()
    }
  })

  test('multi-field commands navigate without submitting and lock during prompt generation', async ({ page, context }) => {
    await context.grantPermissions(['local-network-access'], { origin: new URL(site).origin })
    await openClient(page)
    const { next, publish, stop } = startHost()
    const dialog = page.getByRole('dialog')
    const button = (name: string) => dialog.getByRole('button', { name, exact: true })
    try {
      await pair(page, Buffer.from(await next(), 'base64'), next)
      for (const [title, first, second] of [
        ['Subagent Limits', 'Subagent Depth', 'Maximum Concurrent Subagents'],
        ['Custom Command Arguments', 'TOPIC (required)', 'LANGUAGE (required)'],
        ['MCP Prompt Arguments', 'Topic (required)', 'Style (optional)'],
      ]) {
        const panel = {
          id: 'arguments', title, selected: -1, cursor: 1, input: '2', request_id: 'panel:1:0',
          fields: [{ label: first, value: '2', focused: true, cursor: 1 }, { label: second, value: '', focused: false, cursor: 0 }],
        }
        publish('snapshot', { ...snapshot, screen: { ...screen, focus: 'dialog' }, panel })
        await expect(dialog).toHaveAccessibleName(title)
        await expect(dialog.getByRole('textbox')).toHaveAccessibleName(`${first} · Terminal input`)
        await expect(button('Previous field')).toBeDisabled()
        await button('Next field').tap()
        expect(await next()).toEqual({ kind: 'key', payload: { key: 'tab', request_id: 'panel:1:0' } })
        publish('key', { panel: {
          ...panel, request_id: 'panel:1:1', input: '', cursor: 0,
          fields: panel.fields.map((field) => ({ ...field, focused: !field.focused })),
        } })
        await expect(dialog.getByRole('textbox')).toHaveAccessibleName(`${second} · Terminal input`)
        await expect(button('Next field')).toBeDisabled()
        await button('Previous field').tap()
        expect(await next()).toEqual({ kind: 'key', payload: { key: 'tab', shift: true, request_id: 'panel:1:1' } })
      }
      publish('key', { panel: {
        id: 'arguments', title: 'MCP Prompt Arguments', loading: true, selected: -1, cursor: 0, text: 'Generating prompt…',
      } })
      await expect(dialog.getByText('Generating prompt…')).toBeVisible()
      await expect(dialog.getByRole('textbox')).toHaveCount(0)
      await expect(dialog.getByRole('button')).toHaveCount(0)
      publish('result', snapshot)
      await expect(dialog).toHaveCount(0)
      await expect(page.getByLabel('Terminal input')).toBeVisible()
    } finally {
      stop()
    }
  })

  test('Describe keeps queued head text but drops stale field actions before showing the result', async ({ page, context }) => {
    await context.grantPermissions(['local-network-access'], { origin: new URL(site).origin })
    await openClient(page)
    // NOTE: Hold the send callback until the host has advanced to the next field.
    await page.evaluate(() => {
      const resume = new Promise<void>((resolve) => {
        window.addEventListener('resume-input', () => resolve(), { once: true })
      })
      Object.defineProperty(window, 'startAngelaRemote', {
        configurable: true,
        set(start: typeof startAngelaRemote) {
          const delayed: typeof startAngelaRemote = (address, key, receive, sent, disconnected) =>
            start(address, key, receive, () => void resume.then(sent), disconnected)
          Object.defineProperty(window, 'startAngelaRemote', { value: delayed })
        },
      })
    })
    const { next, publish, stop } = startHost()
    const dialog = page.getByRole('dialog')
    const enter = dialog.getByRole('button', { name: 'Enter', exact: true })
    const base = { label: 'Base Branch', value: 'main', focused: true, cursor: 4 }
    const head = { label: 'Head Branch', value: '', focused: false, cursor: 0 }
    const form = {
      id: 'arguments', title: 'Describe Branch Changes', selected: -1, request_id: 'panel:1:0',
      input: base.value, cursor: base.cursor, fields: [base, head],
    }
    try {
      await pair(page, Buffer.from(await next(), 'base64'), next)
      publish('snapshot', { ...snapshot, screen: { ...screen, focus: 'dialog' }, panel: form })
      await expect(dialog.getByRole('textbox')).toHaveAccessibleName(/Base Branch/)
      await enter.tap()
      expect(await next()).toEqual({ kind: 'key', payload: { key: 'enter', request_id: 'panel:1:0' } })
      const field = dialog.getByRole('textbox')
      await field.press('d')
      await page.keyboard.insertText('ev')
      await enter.tap()
      await dialog.getByRole('button', { name: 'Next field' }).tap()
      await field.press('Control+ArrowLeft')
      publish('key', { panel: {
        ...form, request_id: 'panel:1:1', input: '', cursor: 0,
        fields: [{ ...base, focused: false }, { ...head, focused: true }],
      } })
      await expect(dialog.getByRole('textbox')).toHaveAccessibleName(/Head Branch/)
      await expect(dialog.getByText('main', { exact: true })).toBeVisible()
      await page.evaluate(() => window.dispatchEvent(new Event('resume-input')))
      await enter.tap()
      expect(await next()).toMatchObject({ kind: 'key', payload: { key: 'd', text: 'd' } })
      expect(await next()).toEqual({ kind: 'key', payload: { key: 'extended', text: 'ev' } })
      expect(await next()).toEqual({ kind: 'key', payload: { key: 'enter', request_id: 'panel:1:1' } })
      const viewer = { id: 'viewer', title: 'Describe', request_id: 'panel:2', selected: -1, cursor: 0, text: '## Summary\nAdds x.' }
      publish('result', { panel: viewer })
      await expect(dialog).toHaveAccessibleName(viewer.title)
      await expect(dialog).toContainText(viewer.text)
      await expect(dialog.getByRole('textbox')).toHaveCount(0)
      await page.keyboard.press('Escape')
      expect(await next()).toEqual({ kind: 'key', payload: { key: 'esc', request_id: 'panel:2' } })
      await dialog.getByRole('button', { name: 'Close panel' }).tap()
      expect(await next()).toEqual({ kind: 'key', payload: { key: 'esc', request_id: 'panel:2' } })
    } finally {
      stop()
    }
  })

  test('typing stays visible until the terminal confirms or corrects it', async ({ page, context }) => {
    await context.grantPermissions(['local-network-access'], { origin: new URL(site).origin })
    await openClient(page)
    const { next, publish, stop } = startHost()
    try {
      await pair(page, Buffer.from(await next(), 'base64'), next)
      const editor = (text: string) => ({
        ...snapshot.editor, draft: `abc\n𐐀${text}Z`, line: 1, column: 1 + [...text].length,
      })
      publish('snapshot', { ...snapshot, editor: editor('') })
      const field = page.getByLabel('Terminal input')
      const draft = page.locator('.draft')
      await field.tap()
      await field.press('a')
      await page.keyboard.insertText('中文')
      await field.press('Backspace')
      await expect(draft).toHaveText(editor('a中').draft)
      expect(await next()).toMatchObject({ kind: 'key', payload: { key: 'a', text: 'a' } })
      expect(await next()).toMatchObject({ kind: 'key_release', payload: { key: 'a' } })
      expect(await next()).toEqual({ kind: 'key', payload: { key: 'extended', text: '中文' } })
      expect(await next()).toMatchObject({ kind: 'key', payload: { key: 'backspace' } })
      expect(await next()).toMatchObject({ kind: 'key_release', payload: { key: 'backspace' } })
      publish('key', { editor: editor('a') })
      publish('key_release', {})
      publish('result', { screen: { ...screen, busy: true } })
      await expect(page.getByText('Working', { exact: true })).toBeVisible()
      await expect(draft).toHaveText(editor('a中').draft)
      publish('key', { editor: editor('a中文') })
      publish('key', { editor: editor('a中') })
      await page.keyboard.insertText('b')
      await expect(draft).toHaveText(editor('a中b').draft)
      publish('key', { editor: editor('corrected') })
      await expect(draft).toHaveText(editor('corrected').draft)
      await page.keyboard.insertText('ignored')
      await expect(draft).toHaveText(editor('correctedignored').draft)
      publish('key', {})
      await expect(draft).toHaveText(editor('corrected').draft)
      await page.keyboard.insertText('discard')
      await expect(draft).toHaveText(editor('correcteddiscard').draft)
      publish('session', { ...snapshot, screen: { ...screen, session_id: 'another' } })
      await expect(page.locator('.hint')).toBeVisible()
      await field.pressSequentially('/new')
      await expect(page.locator('.hint')).toBeVisible()
    } finally {
      stop()
    }
  })

  test('tapping Send commits the last word before Enter', async ({ page, context }) => {
    await context.grantPermissions(['local-network-access'], { origin: new URL(site).origin })
    await openClient(page)
    const { next, publish, stop } = startHost()
    try {
      await pair(page, Buffer.from(await next(), 'base64'), next)
      publish('snapshot', snapshot)
      const field = page.getByLabel('Terminal input')
      await field.tap()
      const ime = await context.newCDPSession(page)
      const compose = (text: string) =>
        ime.send('Input.imeSetComposition', { text, selectionStart: text.length, selectionEnd: text.length })
      await compose('cancel')
      await compose('')
      await compose('nihao')
      await page.keyboard.insertText('你好')
      expect(await next()).toEqual({ kind: 'key', payload: { key: 'extended', text: '你好' } })
      await expect(page.locator('.draft')).toHaveText('你好')
      publish('key', { editor: { ...snapshot.editor, draft: '你好', column: 2 } })
      await compose('안')
      await compose('안녕')
      await expect(page.locator('.draft')).toHaveText('你好안녕')
      await page.getByRole('button', { name: 'Send', exact: true }).tap()
      expect(await next()).toEqual({ kind: 'key', payload: { key: 'extended', text: '안녕' } })
      expect(await next()).toEqual({ kind: 'key', payload: { key: 'enter' } })
      await expect(page.locator('.composing')).toBeEmpty()
      await expect(page.locator('.draft')).toHaveText('你好안녕')
      publish('key', { editor: { ...snapshot.editor, draft: '你好안녕', column: 4 } })
      publish('key', { editor: snapshot.editor })
      await expect(page.locator('.hint')).toBeVisible()
      await expect(field).toBeFocused()
    } finally {
      stop()
    }
  })

  test('the field can supply the final text without compositionend data', async ({ page }) => {
    await openClient(page)
    await page.getByText('Skip pairing · Preview').tap()
    const field = page.getByLabel('Terminal input')
    await field.tap()
    await field.dispatchEvent('compositionstart')
    await field.evaluate(commitComposition, '日本語')
    await field.dispatchEvent('compositionend')
    await field.evaluate(commitComposition, 'العربية')
    await field.dispatchEvent('compositionstart')
    await field.evaluate((el) => {
      el.dispatchEvent(new CompositionEvent('compositionend', { data: '文', bubbles: true }))
    })
    await field.evaluate(commitComposition, '文')
    await expect(page.locator('.draft')).toHaveText('日本語العربية文')
  })

  test('the keyboard can replace a printable key or start composition instead', async ({ page, context }) => {
    await openClient(page)
    await page.getByText('Skip pairing · Preview').tap()
    await page.getByLabel('Terminal input').tap()
    const ime = await context.newCDPSession(page)
    await ime.send('Input.dispatchKeyEvent', { type: 'keyDown', key: 'e', code: 'KeyE', text: 'é' })
    await ime.send('Input.dispatchKeyEvent', { type: 'keyUp', key: 'e', code: 'KeyE' })
    await ime.send('Input.dispatchKeyEvent', { type: 'rawKeyDown', key: 'k', code: 'KeyK' })
    await ime.send('Input.imeSetComposition', { text: 'か', selectionStart: 1, selectionEnd: 1 })
    await ime.send('Input.dispatchKeyEvent', { type: 'keyUp', key: 'k', code: 'KeyK' })
    await page.keyboard.insertText('かな')
    await expect(page.locator('.draft')).toHaveText('éかな')
  })
})

test('composer shortcuts target the active host panel and session actions require confirmation', async ({ page, context }) => {
  await context.grantPermissions(['local-network-access'], { origin: new URL(site).origin })
  await page.setViewportSize({ width: 360, height: 640 })
  await openClient(page)
  const { next, publish, stop } = startHost()
  const button = (name: string) => page.getByRole('button', { name, exact: true })
  try {
    await pair(page, Buffer.from(await next(), 'base64'), next)
    publish('snapshot', snapshot)
    await button('Model').click()
    expect(await next()).toMatchObject({ kind: 'key', payload: { key: 'l', ctrl: true } })
    await button('Agent').click()
    expect(await next()).toMatchObject({ kind: 'key', payload: { key: 'p', ctrl: true } })
    const dialog = { ...screen, focus: 'dialog' }
    publish('key', {
      screen: dialog,
      panel: {
        id: 'commands', title: 'Commands: System', request_id: 'commands', selected: 0,
        options: [{ id: 'first', label: 'New session' }],
      },
    })
    expect(await next()).toEqual({
      kind: 'key', payload: { key: 'extended', text: 'agent', request_id: 'commands', option_id: 'first' },
    })
    publish('key', { screen, panel: snapshot.panel })
    await button('/sessions').click()
    expect(await next()).toMatchObject({ kind: 'key', payload: { key: 's', ctrl: true } })
    const sessions = {
      id: 'session', title: 'Sessions', request_id: 'list', selected: 0,
      options: [{ id: 'a', label: 'First' }, { id: 'b', label: 'Second' }],
    }
    publish('key', { screen: dialog, panel: sessions })
    await button('Second').click()
    expect(await next()).toMatchObject({ kind: 'key', payload: { key: 'down' } })
    for (const name of ['Open', 'Rename', 'Delete']) await expect(button(name)).toBeDisabled()
    publish('key', { panel: { ...sessions, selected: 1 } })
    await button('Rename').click()
    expect(await next()).toEqual({
      kind: 'key', payload: { key: 'r', ctrl: true, request_id: 'list', option_id: 'b' },
    })
    await button('Delete').click()
    expect(await next()).toEqual({
      kind: 'key', payload: { key: 'x', ctrl: true, request_id: 'list', option_id: 'b' },
    })
    publish('key', {
      panel: { ...sessions, title: 'Delete selected session? (y/n)', selected: 1, request_id: 'confirm' },
    })
    await expect(button('First')).toHaveCount(0)
    await expect(button('Enter')).toBeDisabled()
    await button('No').click()
    expect(await next()).toEqual({ kind: 'key', payload: { key: 'n', request_id: 'confirm', option_id: 'b' } })
  } finally {
    stop()
  }
})

test('remote model switching waits for the host and binds the highlighted catalog or variant row', async ({ page, context }) => {
  await context.grantPermissions(['local-network-access'], { origin: new URL(site).origin })
  await openClient(page)
  const { next, publish, stop } = startHost()
  const button = (name: string) => page.getByRole('button', { name, exact: true })
  const field = page.getByLabel('Terminal input')
  const enter = button('Enter')
  const active = { ...screen, agent_name: 'Coder', model_name: 'Sol', model_provider: 'Local', model_variant: 'fast' }
  const dialog = { ...active, focus: 'dialog' }
  const echo = { label: 'Echo', description: 'North' }
  const catalog = {
    id: 'models', request_id: 'catalog', title: 'Switch model', selected: 1,
    options: [
      { label: 'Recent', disabled: true },
      { ...echo, id: 'recent:echo' },
      { label: 'Catalog', disabled: true },
      { id: 'nova', label: 'Nova', description: 'South', unavailable_reason: 'Set up on host' },
      { ...echo, id: 'catalog:echo' },
    ],
  }
  try {
    await pair(page, Buffer.from(await next(), 'base64'), next)
    publish('snapshot', { ...snapshot, screen: active })
    await expect(button('Agent')).toHaveText('Coder')
    await expect(button('Agent')).toHaveAccessibleDescription('Coder')
    await expect(button('Model')).toHaveText('Sol')
    await expect(button('Model')).toHaveAccessibleDescription('Sol · Local · fast')
    await button('Actions').click()
    await expect(page.getByRole('dialog')).toContainText('Model: Sol · Local · fast')
    await page.getByRole('button', { name: /^Models/ }).click()
    expect(await next()).toEqual({ kind: 'key', payload: { key: 'l', ctrl: true } })
    publish('key', { screen: dialog, panel: catalog })
    const unavailable = page.getByRole('button', { name: /Nova South · Set up on host/ })
    const copies = page.getByRole('button', { name: /Echo North/ })
    await expect(page.locator('.picker')).toContainText('Manage credentials locally on the host')
    await expect(button('Catalog')).toBeDisabled()
    await expect(copies).toHaveCount(2)
    await unavailable.click()
    expect(await next()).toEqual({ kind: 'key', payload: { key: 'down' } })
    await expect(enter).toBeDisabled()
    await expect(copies.first()).toHaveAttribute('aria-current', 'true')
    await field.press('Enter')
    await field.press('Control+y')
    publish('key', { panel: { ...catalog, selected: 3 } })
    await expect(unavailable).toHaveAttribute('aria-current', 'true')
    await expect(enter).toBeDisabled()
    for (const key of ['Enter', 'NumpadEnter', 'Control+y', 'Control+e']) await field.press(key)
    await field.press('ArrowUp')
    expect(await next()).toEqual({ kind: 'key', payload: { key: 'up' } })
    expect(await next()).toEqual({ kind: 'key_release', payload: { key: 'up' } })
    publish('key', { panel: catalog })
    await expect(enter).toBeEnabled()
    await field.press('Control+e')
    await copies.last().click()
    for (let i = 0; i < 2; i++) expect(await next()).toEqual({ kind: 'key', payload: { key: 'down' } })
    // NOTE: The window slides before the cursor reaches the destination.
    publish('key', { panel: { ...catalog, options: catalog.options.slice(2), selected: 1 } })
    await expect(copies).toHaveCount(1)
    await expect(page.getByText(/Waiting for selection/)).toBeVisible()
    publish('key', { panel: { ...catalog, options: catalog.options.slice(2), selected: 2 } })
    await enter.click()
    expect(await next()).toEqual({
      kind: 'key', payload: { key: 'enter', request_id: 'catalog', option_id: 'catalog:echo' },
    })

    const variants = {
      id: 'variants', request_id: 'variants:1', title: 'Choose variant', selected: 0,
      options: [{ id: 'fast', label: 'Fast' }, { id: 'full', label: 'Full' }],
    }
    publish('key', { panel: variants })
    await button('Full').click()
    expect(await next()).toEqual({ kind: 'key', payload: { key: 'down' } })
    await field.press('f')
    expect(await next()).toEqual({ kind: 'key', payload: { key: 'f', text: 'f' } })
    expect(await next()).toEqual({ kind: 'key_release', payload: { key: 'f' } })
    const filtered = { ...variants, input: 'f', cursor: 1 }
    publish('key', { panel: filtered })
    await expect(page.locator('.draft')).toHaveText('f')
    await expect(enter).toBeEnabled()
    await button('Full').click()
    expect(await next()).toEqual({ kind: 'key', payload: { key: 'down' } })
    publish('result', { panel: { ...filtered, options: variants.options.slice(0, 1) } })
    await expect(enter).toBeEnabled()
    publish('key', { panel: { ...filtered, options: [], selected: -1 } })
    await expect(page.locator('.picker')).toContainText('No matches')
    await expect(enter).toBeDisabled()
    await field.press('Enter')
    await field.press('Control+y')
    publish('key', { panel: { ...filtered, options: [{ label: 'Missing ID' }] } })
    await expect(button('Missing ID')).toBeVisible()
    await expect(enter).toBeDisabled()
    await field.press('Enter')
    publish('key', { panel: { ...filtered, selected: 1 } })
    await expect(enter).toBeEnabled()
    await field.press('Control+y')
    expect(await next()).toEqual({
      kind: 'key', payload: { key: 'y', ctrl: true, request_id: 'variants:1', option_id: 'full' },
    })
    expect(await next()).toMatchObject({ kind: 'key_release', payload: { key: 'y' } })
    publish('key', { screen: active, panel: snapshot.panel })
    await expect(button('Model')).toHaveText('Sol')
    publish('result', { screen: { ...active, model_name: 'Echo', model_provider: 'North', model_variant: 'Full' } })
    await expect(button('Model')).toHaveText('Echo')
    await expect(button('Model')).toHaveAccessibleDescription('Echo · North · Full')
    await field.press('Control+e')
    expect(await next()).toEqual({ kind: 'key', payload: { key: 'e', ctrl: true } })
    expect(await next()).toMatchObject({ kind: 'key_release', payload: { key: 'e' } })
  } finally {
    stop()
  }
})

test('remote model locks leave agent switching available and notices stay with the host session', async ({ page, context }) => {
  await context.grantPermissions(['local-network-access'], { origin: new URL(site).origin })
  await openClient(page)
  const { next, publish, stop } = startHost()
  const button = (name: string) => page.getByRole('button', { name, exact: true })
  const field = page.getByLabel('Terminal input')
  const locked = {
    ...screen, page: 'chat', session_id: 'locked', model_locked: true, model_notice: 'Model change failed',
    agent_name: 'Planner', model_name: 'Luna', model_provider: 'Local', model_variant: 'High',
  }
  try {
    await pair(page, Buffer.from(await next(), 'base64'), next)
    publish('snapshot', { ...snapshot, screen: locked })
    const notice = page.getByRole('status').filter({ hasText: locked.model_notice })
    await expect(notice).toBeVisible()
    await expect(button('Model')).toBeDisabled()
    await expect(page.getByText(/Use Switch Agent Model/)).toBeVisible()
    await field.press('Control+l')
    await field.press('Control+m')
    await button('Actions').click()
    await expect(page.getByRole('button', { name: /^Models/ })).toBeDisabled()
    await expect(button('Commands Ctrl P')).toBeEnabled()
    await button('Close actions').click()
    await button('Agent').click()
    expect(await next()).toEqual({ kind: 'key', payload: { key: 'p', ctrl: true } })
    const command = { id: 'commands', request_id: 'commands', title: 'Commands', selected: 0 }
    publish('key', {
      screen: { ...locked, focus: 'dialog' },
      panel: { ...command, options: [{ id: 'new', label: 'New session' }] },
    })
    expect(await next()).toEqual({
      kind: 'key', payload: { key: 'extended', text: 'agent', request_id: 'commands', option_id: 'new' },
    })
    await expect(notice).toHaveCount(0)
    for (const [id, label] of [
      ['commands', 'Switch Agent Model'],
      ['agent-model-agents', 'Planner'],
      ['agent-model-models', 'Sol'],
      ['agent-model-variants', 'Fast'],
    ]) {
      const panel = { id, title: label, request_id: id, selected: 0, options: [{ id: label, label }] }
      publish('key', { panel })
      await expect(page.locator('.picker h2')).toHaveText(label)
      if (id === 'agent-model-models') await field.press('Control+e')
      await button('Enter').click()
      expect(await next()).toEqual({ kind: 'key', payload: { key: 'enter', request_id: id, option_id: label } })
    }
    publish('session', {
      screen: { ...screen, session_id: 'replacement' }, panel: snapshot.panel, viewport: snapshot.viewport,
    })
    await expect(button('Agent')).toHaveText('Agent')
    await expect(button('Model')).toHaveText('Model')
    await expect(notice).toHaveCount(0)
    await expect(page.getByText(/Use Switch Agent Model/)).toHaveCount(0)
    await button('Model').click()
    expect(await next()).toEqual({ kind: 'key', payload: { key: 'l', ctrl: true } })
  } finally {
    stop()
  }
})

test('remote model stacks bind toggle and reorder in both scopes and fit narrow screens', async ({ page, context }) => {
  await context.grantPermissions(['local-network-access'], { origin: new URL(site).origin })
  await openClient(page)
  const { next, publish, stop } = startHost()
  const button = (name: string) => page.getByRole('button', { name, exact: true })
  const field = page.getByLabel('Terminal input')
  const sizes = [{ width: 360, height: 700 }, { width: 720, height: 360 }]
  const active = {
    ...screen, agent_name: 'agent'.repeat(24), model_name: 'model'.repeat(24),
    model_provider: 'provider'.repeat(16), model_variant: 'variant'.repeat(16),
  }
  try {
    await pair(page, Buffer.from(await next(), 'base64'), next)
    publish('snapshot', { ...snapshot, screen: active })
    for (const size of sizes) {
      await page.setViewportSize(size)
      for (const label of ['Agent', 'Model', 'Permission mode', 'Send']) {
        await expect(button(label)).toBeInViewport({ ratio: 1 })
      }
      await expect(button('Model')).toHaveText(active.model_name)
      expect(await page.locator('.composer').evaluate((el) => el.scrollWidth <= el.clientWidth)).toBe(true)
      await button('Actions').click()
      await expect(page.getByRole('dialog')).toContainText(active.model_variant)
      expect(await page.getByRole('dialog').evaluate((el) => el.scrollWidth <= el.clientWidth)).toBe(true)
      await button('Close actions').click()
    }
    for (const id of ['stack-variants', 'agent-model-stack-variants']) {
      const options = [
        { id: 'first', label: 'First' },
        { id: 'second', label: active.model_variant, description: active.model_provider },
      ]
      const panel = { id, title: 'Stack variants', request_id: id, options, selected: 0 }
      publish('key', { screen: { ...active, focus: 'dialog', model_locked: id.startsWith('agent-') }, panel })
      const controls = ['Toggle', 'Move up', 'Move down']
      const row = page.locator('.picker .option').last()
      await row.click()
      expect(await next()).toEqual({ kind: 'key', payload: { key: 'down' } })
      for (const label of [...controls, 'Enter']) await expect(button(label)).toBeDisabled()
      for (const key of ['Space', 'Shift+ArrowUp', 'Shift+ArrowDown', 'Enter']) await field.press(key)
      publish('key', { panel: { ...panel, selected: 1 } })
      await expect(row).toHaveAttribute('aria-current', 'true')
      for (const size of sizes) {
        await page.setViewportSize(size)
        for (const label of [...controls, 'Enter', 'Close panel']) {
          await expect(button(label)).toBeInViewport({ ratio: 1 })
        }
        await expect(row).toBeInViewport()
        for (const selector of ['.panel-body', '.composer']) {
          expect(await page.locator(selector).evaluate((el) => el.scrollWidth <= el.clientWidth)).toBe(true)
        }
      }
      const binding = { request_id: id, option_id: 'second' }
      for (const [label, shortcut, key] of [
        ['Toggle', 'Space', 'space'],
        ['Move up', 'Shift+ArrowUp', 'up'],
        ['Move down', 'Shift+ArrowDown', 'down'],
      ]) {
        const payload = { ...binding, key, ...(key !== 'space' && { shift: true }) }
        await button(label).click()
        expect(await next()).toEqual({ kind: 'key', payload })
        await expect(button('Toggle')).toHaveAttribute('aria-pressed', 'false')
        await field.press(shortcut)
        expect(await next()).toMatchObject({ kind: 'key', payload })
        expect(await next()).toMatchObject({ kind: 'key_release', payload: { key } })
      }
      publish('key', { panel: { ...panel, selected: 1, options: [options[0], { ...options[1], selected: true }] } })
      await expect(button('Toggle')).toHaveAttribute('aria-pressed', 'true')
      await button('Enter').click()
      expect(await next()).toEqual({ kind: 'key', payload: { ...binding, key: 'enter' } })
      publish('key', { panel: { ...panel, input: 'zzz', cursor: 3, selected: -1, options: [] } })
      await expect(page.getByText('No matches')).toBeVisible()
      for (const label of controls) await expect(button(label)).toBeDisabled()
      await field.press('Space')
      await field.press('Shift+ArrowDown')
      await button('Enter').click()
      expect(await next()).toEqual({ kind: 'key', payload: { key: 'enter', request_id: id } })
      await field.press('Control+y')
      expect(await next()).toEqual({ kind: 'key', payload: { key: 'y', ctrl: true, request_id: id } })
      expect(await next()).toMatchObject({ kind: 'key_release', payload: { key: 'y' } })
      publish('key', { panel })
      await expect(button('First')).toBeVisible()
      await field.press('Escape')
      expect(await next()).toEqual({ kind: 'key', payload: { key: 'esc' } })
      expect(await next()).toEqual({ kind: 'key_release', payload: { key: 'esc' } })
      publish('key', { screen: active, panel: snapshot.panel })
      await expect(button('Model')).toHaveText(active.model_name)
    }
  } finally {
    stop()
  }
})

test('live reasoning and tools fold into the reply and remain available after reconnect', async ({ page, context }) => {
  await context.grantPermissions(['local-network-access'], { origin: new URL(site).origin })
  await openClient(page)
  const { next, publish, stop } = startHost()
  try {
    const qr = Buffer.from(await next(), 'base64')
    const chat = { ...screen, page: 'chat', session_id: 'work', history_cursor: 'latest', supports_images: true }
    const busy = { ...chat, busy: true }
    async function connect(working: boolean) {
      await pair(page, qr, next)
      publish('snapshot', { ...snapshot, screen: working ? busy : chat, activity: working ? 'Thinking' : '' })
      expect(await next()).toEqual({ kind: 'history', payload: { history_cursor: 'latest' } })
    }
    const prompt = { id: 'prompt', role: 'user', text: 'Check the build' }
    const thought = { id: 'first', role: 'assistant', thinking: '**Checking** the build' }
    const read = { id: 'tool', role: 'tool', tool: 'Read', target: 'main.go', status: 'running' }
    const done = { ...read, status: 'success' }
    const reply = { id: 'reply', role: 'assistant', thinking: 'Checked the entry point', thinking_seconds: 4, text: 'Ready' }
    const finished = { ...thought, thinking_seconds: 8 }
    const tail = (items: Item[]) => ({ mode: 'tail', cursor: 'latest', ids: items.map((item) => item.id), items })
    const history = tail([prompt, finished, done, reply])
    const summary = page.locator('.step-summary')
    const more = page.getByRole('button', { name: 'More options' })
    const field = page.getByLabel('Terminal input')
    const activity = page.locator('.turn-activity')
    await connect(true)
    publish('history', { history: tail([prompt, thought]) })
    await expect(page.locator('.thought strong')).toHaveText('Checking')
    await expect(summary).toHaveAttribute('aria-expanded', 'true')
    await expect(activity).toHaveText('Thinking')
    publish('result', { activity: 'Thinking (6s)' })
    await expect(activity).toHaveText('Thinking (6s)')
    await field.press('x')
    expect(await next()).toMatchObject({ kind: 'key', payload: { key: 'x' } })
    expect(await next()).toMatchObject({ kind: 'key_release', payload: { key: 'x' } })
    publish('message', {
      history: tail([prompt, { ...thought, thinking: 'Updated ![alt](https://example.invalid/image) <img src="x" />' }]),
    })
    await expect(page.locator('.thought')).toContainText('Updated alt')
    await expect(page.locator('.thought img')).toHaveCount(0)
    publish('message', {
      activity: 'Read main.go',
      history: tail([prompt, finished, read, { id: 'queued', role: 'user', status: 'queued', text: 'Later' }]),
    })
    await expect(page.locator('.tool')).toContainText('main.go')
    await expect(page.locator('.tool')).toContainText('Running')
    publish('message', { history })
    await expect(summary).toHaveText('Thought for 12s · 1 tool')
    await expect(summary).toHaveAttribute('aria-expanded', 'false')
    await expect(page.getByText('Ready', { exact: true })).toBeVisible()
    await summary.click()
    publish('result', { screen: chat, activity: '' })
    await expect(activity).toHaveCount(0)
    await expect(page.getByText(reply.thinking)).toBeVisible()
    await expect(page.locator('[data-id="reply"]')).toHaveCount(1)
    await expect(field).toBeFocused()
    await page.getByLabel('Disconnect').click()
    await connect(false)
    publish('history', { history })
    await expect(summary).toHaveAttribute('aria-expanded', 'false')
    await summary.click()
    await expect(page.getByText(reply.thinking)).toBeVisible()
    await more.click()
    const chooser = page.waitForEvent('filechooser')
    await page.getByRole('button', { name: 'Attach PNG' }).click()
    await (await chooser).setFiles([])
    await expect(page.getByRole('dialog')).toBeHidden()
    await more.click()
    await page.getByRole('button', { name: 'Terminal keys' }).click()
    await expect(page.getByRole('dialog')).toBeHidden()
    await expect(page.getByRole('button', { name: 'New line' })).toBeVisible()
    await more.click()
    await page.getByRole('button', { name: 'Terminal keys' }).click()
    for (const colorScheme of ['dark', 'light'] as const) {
      await page.emulateMedia({ colorScheme })
      const background = colorScheme === 'dark' ? 'rgb(0, 0, 0)' : 'rgb(255, 255, 255)'
      await expect(page.locator('html')).toHaveCSS('background-color', background)
      for (const [width, height] of [[1440, 800], [720, 360], [360, 720]]) {
        await page.setViewportSize({ width, height })
        const send = page.getByRole('button', { name: 'Send' })
        await expect(send).toBeInViewport({ ratio: 1 })
        await expect(more).toBeInViewport({ ratio: 1 })
        const box = (await send.boundingBox())!
        expect(box.width).toBeCloseTo(box.height, 0)
        expect(await page.locator('.composer').evaluate((el) => el.scrollWidth <= el.clientWidth)).toBe(true)
        const input = (await field.boundingBox())!
        expect(input.height).toBeLessThan(48)
        expect(Math.abs(input.y - box.y)).toBeLessThan(6)
        expect(input.x + input.width).toBeLessThanOrEqual(box.x)
        const toolbar = (await more.boundingBox())!
        expect(toolbar.y).toBeGreaterThanOrEqual(box.y + box.height)
      }
    }
  } finally {
    stop()
  }
})

test('Bash identifies the model request until a hook rewrite is reported', async ({ page, context }) => {
  await context.grantPermissions(['local-network-access'], { origin: new URL(site).origin })
  await openClient(page)
  const { next, publish, stop } = startHost()
  try {
    await pair(page, Buffer.from(await next(), 'base64'), next)
    const chat = { ...screen, page: 'chat', session_id: 'rewrite', busy: true }
    const request = { id: 'bash', role: 'tool', tool: 'Bash', text: 'git status' }
    const viewport = { ...snapshot.viewport, ids: [request.id], selected: request.id }
    const row = page.locator('[data-id="bash"]')
    for (const [status, label] of [['awaiting_permission', 'Awaiting permission'], ['running', 'Running'], ['success', 'Done']]) {
      const item = { ...request, status, input_rewritten: status === 'success' }
      publish('snapshot', { ...snapshot, screen: chat, viewport: { ...viewport, items: [item] } })
      await expect(row).toContainText(label)
      await expect(row.locator('code')).toHaveText(request.text)
      await expect(row).toContainText(status === 'success' ? 'A hook changed the input. Original command:' : 'Original model request:')
    }
  } finally {
    stop()
  }
})

test('long steps stay open while reading and collapse on return to the latest reply', async ({ page, context }) => {
  await context.grantPermissions(['local-network-access'], { origin: new URL(site).origin })
  await openClient(page)
  const { next, publish, stop } = startHost()
  try {
    await pair(page, Buffer.from(await next(), 'base64'), next)
    const chat = { ...screen, page: 'chat', session_id: 'long' }
    const thought = { id: 'a', role: 'assistant', thinking: 'Long update.\n\n'.repeat(80) }
    const tools = ['Read', 'Edit', 'Bash'].map((tool) => ({ id: tool, role: 'tool', tool, status: 'success' }))
    const viewport = { ...snapshot.viewport, ids: ['a', 'Read', 'Edit', 'Bash'], items: [thought, ...tools] }
    publish('snapshot', { ...snapshot, screen: { ...chat, busy: true }, viewport })
    const log = page.locator('.log')
    const summary = page.getByRole('button', { name: 'Thought · 3 tools' })
    await expect(summary).toHaveAttribute('aria-expanded', 'true')
    await expect(page.locator('.tool').last()).toBeInViewport()
    await log.evaluate((el) => { el.scrollTop = 320 })
    const latest = page.getByTitle('Follow latest')
    await expect(latest).toBeVisible()
    const reply = { id: 'b', role: 'assistant', text: 'Ready' }
    publish('result', { screen: chat, viewport: { ...viewport, ids: [...viewport.ids, 'b'], items: [reply] } })
    await expect(page.getByText('Ready', { exact: true })).not.toBeInViewport()
    await expect(page.getByText('Ready', { exact: true })).toHaveCount(1)
    await expect(summary).toHaveAttribute('aria-expanded', 'true')
    expect(await log.evaluate((el) => el.scrollTop)).toBe(320)
    await latest.click()
    await expect(summary).toHaveAttribute('aria-expanded', 'false')
    await expect(page.getByText('Ready', { exact: true })).toBeInViewport()
  } finally {
    stop()
  }
})

test('mobile panels keep the current row visible and bind Sandbox controls to their paths', async ({
  page,
  context,
}) => {
  await context.grantPermissions(['local-network-access'], { origin: new URL(site).origin })
  await page.setViewportSize({ width: 360, height: 700 })
  await openClient(page)
  const { next, publish, stop } = startHost()
  try {
    await pair(page, Buffer.from(await next(), 'base64'), next)
    const rows = Array.from({ length: 30 }, (_, i) => ({ id: String(i), role: 'user', text: `Message ${i}` }))
    const chat = { ...screen, page: 'chat', session_id: 'example' }
    publish('snapshot', {
      ...snapshot,
      screen: chat,
      viewport: { ...snapshot.viewport, ids: rows.map((r) => r.id), items: rows },
    })
    const log = page.locator('.log')
    await expect(page.getByText('Message 29')).toBeInViewport()
    await log.evaluate((node) => {
      node.scrollTop = 200
    })
    await expect(page.getByTitle('Follow latest')).toBeVisible()
    const actions = page.getByRole('button', { name: 'Actions' })
    await actions.click()
    await expect(page.getByRole('dialog', { name: 'Actions' })).toBeVisible()
    const commands = {
      id: 'commands',
      title: 'Commands: System',
      selected: 1,
      request_id: 'list',
      options: [
        { id: 'help', label: 'Help' },
        { id: 'sandbox', label: 'Enter Sandbox', description: 'Long description '.repeat(8) },
      ],
    }
    publish('application', { screen: { ...chat, focus: 'dialog' }, panel: commands })
    await expect(page.getByRole('dialog', { name: 'Actions' })).toBeHidden()
    const enter = page.getByRole('button', { name: 'Enter', exact: true })
    await expect(page.getByRole('button', { name: /Enter Sandbox/ })).toBeInViewport()
    await expect(page.locator('.conversation')).toHaveAttribute('inert', '')
    await page.setViewportSize({ width: 720, height: 360 })
    await expect(enter).toBeInViewport()
    await expect(page.getByLabel('Disconnect')).toBeInViewport()
    await expect(page.getByLabel('Terminal input')).toBeInViewport()
    publish('key', { panel: { ...commands, options: [], selected: -1 } })
    await expect(page.getByText('No matches')).toBeInViewport()
    await expect(enter).toBeDisabled()
    await page.setViewportSize({ width: 360, height: 700 })
    const fields = ['work', 'logs'].map((name, i) => ({
      label: i ? 'Read-only' : 'Read-write',
      value: `/${name}/` + 'file'.repeat(14),
    }))
    const form = {
      id: 'sandbox',
      title: 'Sandbox',
      request_id: 'form',
      selected: 3,
      fields,
      options: [
        ...fields.flatMap((_, field_index) => [
          { field_index, control: 'path', label: `Path ${field_index + 1}` },
          { field_index, control: 'access', label: `Access ${field_index + 1}` },
          { field_index, control: 'remove', label: `Remove path ${field_index + 1}` },
        ]),
        { control: 'add', label: 'Add path' },
        { control: 'network', label: 'Network: Blocked' },
        { control: 'socket', label: `Unix socket: /${'socket'.repeat(25)}: Allowed` },
        { control: 'continue', label: 'Continue' },
      ].map((option, i) => ({ ...option, id: String(i) })),
    }
    publish('application', { panel: form })
    const second = page.getByRole('group', { name: 'Path 2' })
    await expect(second).toContainText(fields[1].value)
    await expect(second).toContainText('Read-only')
    await expect(second).not.toContainText(fields[0].value)
    await second.getByRole('button', { name: 'Access 2' }).click()
    expect(await next()).toMatchObject({ kind: 'key', payload: { key: 'down' } })
    await expect(enter).toBeDisabled()
    publish('key', { panel: { ...form, selected: 4 } })
    await enter.click()
    expect(await next()).toMatchObject({
      kind: 'key',
      payload: { key: 'enter', request_id: 'form', option_id: '4' },
    })
    publish('key', { panel: { ...form, selected: 9 } })
    await expect(page.getByRole('button', { name: 'Continue' })).toBeInViewport()
    expect(await page.locator('.panel-body').evaluate((el) => el.scrollWidth <= el.clientWidth)).toBe(true)
    await enter.click()
    expect(await next()).toMatchObject({ kind: 'key', payload: { request_id: 'form', option_id: '9' } })
    const confirm = {
      id: 'sandbox',
      title: 'Enter the sandbox?',
      request_id: 'confirm',
      selected: 1,
      fields,
      text: 'Permissions switch to yolo mode. This cannot be undone.',
      options: [
        { id: 'yes', label: 'Enter Sandbox' },
        { id: 'no', label: 'Cancel' },
      ],
    }
    publish('application', { panel: confirm })
    await expect(page.getByText(/Permissions switch/)).toBeInViewport()
    await page.setViewportSize({ width: 720, height: 360 })
    await expect(page.getByRole('button', { name: 'Cancel', exact: true })).toBeInViewport()
    await expect(page.getByText(/Permissions switch/)).toBeInViewport({ ratio: 1 })
    await page.setViewportSize({ width: 360, height: 700 })
    await expect(page.locator('.chosen')).toHaveText('Cancel')
    await expect(second).toHaveCount(0)
    await enter.click()
    expect(await next()).toMatchObject({ kind: 'key', payload: { request_id: 'confirm', option_id: 'no' } })
    publish('application', { screen: chat, panel: snapshot.panel })
    await expect(actions).toBeEnabled()
    await expect.poll(() => log.evaluate((node) => node.scrollTop)).toBe(200)
    expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBe(360)
  } finally {
    stop()
  }
})

test('chat navigation reveals the terminal selection before opening it', async ({ page, context }) => {
  await context.grantPermissions(['local-network-access'], { origin: new URL(site).origin })
  await openClient(page)
  const { next, publish, stop } = startHost()
  try {
    await pair(page, Buffer.from(await next(), 'base64'), next)
    const cursor = 'chat-navigation'
    const item = (id: string) => ({ id, role: 'tool', tool: id, status: 'success' })
    const viewport = (selected: string) => ({
      follow: false,
      selected,
      offset: 0,
      ids: [selected],
      items: [item(selected)],
    })
    publish('snapshot', {
      ...snapshot,
      screen: { ...screen, page: 'chat', session_id: 's', focus: 'chat', history_cursor: cursor },
      viewport: viewport('outside'),
    })
    expect(await next()).toEqual({ kind: 'history', payload: { history_cursor: cursor } })
    publish('history', {
      history: { mode: 'tail', cursor, ids: ['recent'], items: [{ id: 'recent', role: 'assistant', text: 'Recent' }] },
    })
    const field = page.getByLabel('Terminal input')
    const enter = page.getByRole('button', { name: 'Enter', exact: true })
    const recent = page.locator('[data-id="recent"]')
    const selected = page.locator('.messages [aria-current=true]')
    await expect(recent).toBeInViewport()
    await enter.click()
    await expect(selected).toHaveAttribute('data-id', 'outside')
    await expect(selected).toBeInViewport()
    await field.press('PageUp')
    expect(await next()).toMatchObject({ kind: 'key', payload: { key: 'pgup' } })
    expect(await next()).toMatchObject({ kind: 'key_release', payload: { key: 'pgup' } })
    publish('message', {
      screen: { ...screen, page: 'chat', session_id: 's', focus: 'chat', history_cursor: cursor, busy: true },
    })
    await expect(page.getByText('Working', { exact: true })).toBeVisible()
    await enter.click()
    publish('key', { viewport: viewport('earlier') })
    await expect(selected).toHaveAttribute('data-id', 'earlier')
    await expect(selected).toBeInViewport()
    await enter.click()
    expect(await next()).toMatchObject({ kind: 'key', payload: { key: 'enter' } })
    for (const physical of [true, false]) {
      await page.getByTitle('Follow latest').click()
      expect(await next()).toMatchObject({ kind: 'key', payload: { key: 'end', ctrl: true } })
      await expect(recent).toBeInViewport()
      if (physical) await field.press('PageUp')
      else await page.getByRole('button', { name: /^pgup$/i }).click()
      expect(await next()).toMatchObject({ kind: 'key', payload: { key: 'pgup' } })
      if (physical) expect(await next()).toMatchObject({ kind: 'key_release', payload: { key: 'pgup' } })
      const id = physical ? 'keyboard' : 'button'
      publish('key', { viewport: viewport(id) })
      await expect(selected).toHaveAttribute('data-id', id)
      await expect(selected).toBeInViewport()
      await expect(recent).toHaveCount(0)
    }
  } finally {
    stop()
  }
})

test('history restores after reconnect, paginates locally and ignores stale responses', async ({
  page,
  context,
}) => {
  await context.grantPermissions(['local-network-access'], { origin: new URL(site).origin })
  await openClient(page)
  const { next, publish, stop } = startHost()
  try {
    const qr = Buffer.from(await next(), 'base64')
    const connect = () => pair(page, qr, next)
    const request = async (history_cursor: string) => {
      expect(await next()).toEqual({ kind: 'history', payload: { history_cursor } })
    }
    const chat = (session_id: string, history_cursor: string) => ({
      ...screen,
      page: 'chat',
      session_id,
      history_cursor,
    })
    const item = (id: string) => ({ id, role: 'assistant', text: `Message ${id}` })
    const rows = Array.from({ length: 30 }, (_, i) => item(String(i + 1)))
    const ids = rows.map((row) => row.id)
    const log = page.locator('.log')
    const anchor = page.getByText('Message 1', { exact: true })
    const top = () => anchor.evaluate((node) => node.getBoundingClientRect().top)
    const session = chat('a', 'first')
    await connect()
    publish('snapshot', {
      ...snapshot,
      screen: session,
      viewport: { ...snapshot.viewport, ids: ['live'], items: [item('live')] },
    })
    await request('first')
    await expect(page.getByText('Message live')).toBeVisible()
    publish('history', {
      history: { mode: 'tail', cursor: 'first', next_cursor: 'before', ids, items: rows },
    })
    await expect(page.getByText('Message 30')).toBeInViewport()
    await expect(page.getByText('Message live')).toHaveCount(0)
    await log.evaluate((node) => {
      node.scrollTop = 0
    })
    await request('before')
    const offset = await top()
    await log.hover()
    await page.mouse.wheel(0, -200)
    publish('history', {
      history: { mode: 'tail', cursor: 'first', ids: ids.slice(1).concat('31'), items: [item('31')] },
    })
    await expect(page.getByText('Message 31')).not.toBeInViewport()
    publish('history', {
      history: {
        mode: 'older',
        cursor: 'before',
        ids: ['0', '1'],
        items: [item('0'), item('1')],
        next_cursor: 'more',
      },
    })
    await expect(page.getByText('Message 0', { exact: true })).toHaveCount(1)
    await expect(anchor).toHaveCount(1)
    await expect.poll(top).toBeCloseTo(offset, 0)
    publish('history', {
      history: { mode: 'older', cursor: 'before', ids: ['stale'], items: [item('stale')] },
    })
    publish('history', {
      history: {
        mode: 'tail',
        cursor: 'first',
        ids: ids.slice(1).concat('31'),
        items: [{ ...item('31'), text: 'Updated' }],
      },
    })
    await expect(page.getByText('Updated')).toHaveCount(1)
    await expect(page.getByText('Message stale')).toHaveCount(0)
    await expect.poll(top).toBeCloseTo(offset, 0)
    await page.getByText('Load earlier messages').click()
    await request('more')
    publish('history', { history: { mode: 'error', cursor: 'more' } })
    await page.getByText(/Retry/).click()
    await request('more')
    publish('history', { history: { mode: 'older', cursor: 'more', ids: ['start'], items: [item('start')] } })
    await expect(page.getByText('Start of conversation')).toBeVisible()
    await page.getByTitle('Follow latest').click()
    await expect(page.getByText('Updated')).toBeInViewport()
    await expect(page.getByLabel('Scroll terminal up')).toHaveCount(0)
    await page.getByRole('button', { name: 'More options' }).click()
    await page.getByRole('button', { name: 'Browse terminal' }).click()
    expect(await next()).toMatchObject({ kind: 'wheel', payload: { button: 'up' } })
    await expect(page.getByLabel('Scroll terminal up')).toBeVisible()
    await expect(page.getByText('Message live')).toBeInViewport()
    await page.getByTitle('Follow latest').click()
    expect(await next()).toMatchObject({ kind: 'key', payload: { key: 'end', ctrl: true } })
    await expect(page.getByText('Updated')).toBeInViewport()
    publish('session', { screen: chat('b', 'second'), viewport: snapshot.viewport })
    await request('second')
    await expect(anchor).toHaveCount(0)
    publish('history', { history: { mode: 'tail', cursor: 'first', ids: ['stale'], items: [item('stale')] } })
    publish('history', {
      history: { mode: 'tail', cursor: 'second', ids: ['other'], items: [item('other')] },
    })
    await expect(page.getByText('Message other')).toBeVisible()
    await expect(page.getByText('Message stale')).toHaveCount(0)
    publish('session', { screen: chat('a', 'back'), viewport: snapshot.viewport })
    await request('back')
    await expect(page.getByText('Message other')).toHaveCount(0)
    publish('pause', { paused: true })
    await expect(page.getByText('Sharing paused')).toBeVisible()
    publish('snapshot', { ...snapshot, screen: chat('a', 'resumed') })
    await request('resumed')
    publish('history', { history: { mode: 'tail', cursor: 'resumed', ids: ['30'], items: [item('30')] } })
    await expect(page.getByText('Message 30')).toBeVisible()
    await page.getByLabel('Disconnect').click()
    await connect()
    publish('snapshot', { ...snapshot, screen: chat('a', 'reconnected') })
    await request('reconnected')
    publish('history', {
      history: {
        mode: 'tail',
        cursor: 'reconnected',
        ids: ['30', 'offline'],
        items: [item('30'), item('offline')],
      },
    })
    await expect(page.getByText('Message offline')).toBeInViewport()
    await expect(page.locator('article')).toHaveCount(2)
    expect(await page.evaluate(() => [localStorage.length, sessionStorage.length])).toEqual([0, 0])
  } finally {
    stop()
  }
})
