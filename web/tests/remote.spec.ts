import { spawn } from 'node:child_process'
import { createInterface } from 'node:readline'
import { expect, test, type Page } from '@playwright/test'
import { parseLink, project, type Screen } from '../src/protocol'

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

test('Pages client pairs with the Go controller and follows terminal state', async ({ page, context }) => {
  test.slow()
  await context.grantPermissions(['local-network-access'], { origin: new URL(site).origin })
  const host = spawn('go', ['run', './tests/testdata/host.go'], { stdio: ['pipe', 'pipe', 'inherit'] })
  const lines = createInterface({ input: host.stdout })[Symbol.asyncIterator]()
  const next = async () => JSON.parse((await lines.next()).value)
  let seq = 10
  function publish(kind: string, payload: object) {
    host.stdin.write(JSON.stringify({ kind, seq: seq++, payload }) + '\n')
  }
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
      await expect(page.getByText('Shell command', { exact: true })).toBeVisible()
      await expect(page.getByRole('button', { name: 'Run', exact: true })).toBeVisible()
      await expect(page.getByRole('button', { name: 'Send', exact: true })).toHaveCount(0)
      publish('key', { editor: draft })
      await expect(page.getByRole('button', { name: 'Send', exact: true })).toBeVisible()
      await expect(page.getByText('Shell command', { exact: true })).toHaveCount(0)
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
      await expect(page.getByText('Shell command', { exact: true })).toBeVisible()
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
    const options = Array.from({ length: 64 }, (_, i) => ({ label: `Session ${i}` }))
    const sessions = { id: 'session', title: 'Sessions', selected: 0, options }
    publish('application', { screen: { ...screen, focus: 'dialog' }, panel: sessions })
    await test.step('rapid selection changes wait for the host and keep only the last target', async () => {
      for (const i of [1, 5, 2]) await page.getByText(`Session ${i}`, { exact: true }).click()
      expect(await next()).toMatchObject({ kind: 'key', payload: { key: 'down' } })
      publish('key', { panel: { ...sessions, selected: 1 } })
      expect(await next()).toMatchObject({ kind: 'key', payload: { key: 'down' } })
      publish('key', { panel: { ...sessions, selected: 2 } })
      await expect(page.locator('.chosen')).toHaveText('Session 2')
      await page.getByRole('button', { name: 'Enter', exact: true }).click()
      expect(await next()).toMatchObject({ kind: 'key', payload: { key: 'enter' } })
      publish('key', { panel: sessions })
      await expect(page.locator('.chosen')).toHaveText('Session 0')
    })
    await page.getByText('Session 63', { exact: true }).dblclick()
    for (let i = 1; i < options.length; i++) {
      expect(await next()).toMatchObject({ kind: 'key', payload: { key: 'down' } })
    }
    publish('result', { panel: snapshot.panel, screen })
    await expect(page.getByRole('button', { name: 'Send', exact: true })).toBeVisible()
    await field.press('a')
    expect(await next()).toMatchObject({ kind: 'key', payload: { key: 'a', text: 'a' } })
    expect(await next()).toMatchObject({ kind: 'key_release', payload: { key: 'a' } })
    await field.focus()
    for (const text of ['你好', '!pwd', 'enter', 'ctrl+v']) {
      await page.keyboard.insertText(text)
      expect(await next()).toMatchObject({ kind: 'key', payload: { key: 'extended', text } })
    }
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
    await page.getByRole('button', { name: /Sessions/ }).click()
    expect(await next()).toMatchObject({ kind: 'key', payload: { key: 's', ctrl: true } })
    await field.evaluate((el) => {
      el.dispatchEvent(new CompositionEvent('compositionstart', { bubbles: true }))
      el.dispatchEvent(new CompositionEvent('compositionupdate', { data: 'ni', bubbles: true }))
    })
    await expect(page.locator('.composing')).toHaveText('ni')
    const chatScreen = { ...screen, page: 'chat', session_id: 'new' }
    publish('session', {
      screen: chatScreen,
      editor: { ...snapshot.editor, draft: 'local draft', column: 5 },
      viewport: {
        ...snapshot.viewport,
        ids: ['a', 'b', 'c', 'd'],
        items: [
          { id: 'a', role: 'user', text: 'Hello' },
          { id: 'b', role: 'assistant', text: '**Reply** ![hidden](https://example.invalid/tracker)' },
          { id: 'c', role: 'user', text: 'A'.repeat(32000) },
          { id: 'd', role: 'user', text: 'B'.repeat(32000) + 'C'.repeat(2000) },
        ],
      },
    })
    await expect(page.locator('article strong')).toHaveText('Reply')
    await expect(page.locator('article img')).toHaveCount(0)
    await test.step('ignore an old composition after changing sessions and accept a new one', async () => {
      await expect(page.locator('.draft')).toHaveText('local draft')
      await field.evaluate((el) => {
        el.dispatchEvent(new CompositionEvent('compositionend', { data: '你', bubbles: true }))
        el.dispatchEvent(new CompositionEvent('compositionstart', { bubbles: true }))
        el.dispatchEvent(new CompositionEvent('compositionend', { data: '好', bubbles: true }))
      })
      expect(await next()).toMatchObject({ kind: 'key', payload: { text: '好' } })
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
      text: 'Command hidden. Review it locally before allowing.',
      options: [
        { id: 'allow', label: 'Allow' },
        { id: 'allow_session', label: 'Allow for Session' },
        { id: 'deny', label: 'Deny' },
        { id: 'deny_with_reason', label: 'Reason' },
      ],
    }
    publish('application', { screen: { ...chatScreen, focus: 'dialog' }, panel: approval })
    await page.setViewportSize({ width: 375, height: 720 })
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
    host.stdin.end()
  }
})
