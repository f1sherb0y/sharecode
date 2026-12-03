// Real two-browser "Allow follow" opt-out against the disposable local API/database.
import assert from 'node:assert/strict'
import * as Y from 'yjs'
import { HocuspocusProvider } from '@hocuspocus/provider'
import { chromium, firefox, webkit } from 'playwright'
import { createServer } from 'vite'
import { testPort } from './test-ports.mjs'
const API = 'http://127.0.0.1:' + testPort(1)
async function request(path, method = 'GET', body, token) {
  const response = await fetch(API + path, { method, headers: { 'Content-Type': 'application/json', ...(token ? { Authorization: `Bearer ${token}` } : {}) }, body: body ? JSON.stringify(body) : undefined })
  const data = await response.json(); assert(response.ok, JSON.stringify(data)); return data
}
const wait = async (fn, label) => { for (let i = 0; i < 300; i++) { if (await fn()) return; await new Promise(r => setTimeout(r, 25)) } throw Error('Timed out: ' + label) }
const sleep = ms => new Promise(r => setTimeout(r, ms))
const password = 'LocalAudit#2026Strong'
const admin = (await request('/api/auth/login', 'POST', { username: 'audit_admin', password })).token
await request('/api/admin/users', 'POST', { username: 'follow_peer', password, role: 'agent' }, admin)
const peerToken = (await request('/api/auth/login', 'POST', { username: 'follow_peer', password })).token

async function seededRoom(name, language) {
  const { room } = await request('/api/rooms', 'POST', { name, language }, admin)
  const doc = new Y.Doc(), messages = []
  const provider = new HocuspocusProvider({ url: API.replace('http', 'ws') + '/api/ws', name: room.id, document: doc, token: admin, onStateless: ({ payload }) => messages.push(JSON.parse(payload)) })
  try {
    await wait(() => provider.synced, 'seed sync')
    doc.getText('codemirror').insert(0, Array.from({ length: 300 }, (_, i) => `line ${i + 1}`).join('\n\n'))
    const id = crypto.randomUUID(); provider.sendStateless(JSON.stringify({ type: 'durability-barrier', id }))
    await wait(() => messages.some(m => m.type === 'durability-ack' && m.id === id), 'seed durability')
  } finally { provider.destroy(); doc.destroy() }
  return room
}

const web = await createServer({ plugins: [{ name: 'capture-follow-test-editors', enforce: 'pre', transform(source, id) {
  if (id.endsWith('/hooks/use-monaco-editor.ts')) return source.replace('editorInstanceRef.current = editor', 'editorInstanceRef.current = editor; (window as any).__followTest = { editor, provider }')
  if (id.endsWith('/components/features/canvas-view.tsx')) return source.replace('excalidrawAPI={setApi}', 'excalidrawAPI={instance => { setApi(instance); (window as any).__testCanvasApi = instance }}')
} }], cacheDir: 'node_modules/.vite-follow-tests', server: { host: '127.0.0.1', port: testPort(2), strictPort: true, proxy: { '/api': { target: API, changeOrigin: true, ws: true } } }, define: { 'import.meta.env.VITE_API_URL': JSON.stringify(API), 'import.meta.env.VITE_WS_URL': JSON.stringify(API.replace('http', 'ws')) }, logLevel: 'error' })
await web.listen()

const allowFollow = page => page.getByRole('checkbox', { name: 'Allow follow', exact: true })
const followBar = (page, status = 'active') => page.locator(`.follow-indicator[data-follow-status="${status}"]`)
const presenterItem = page => page.getByRole('menuitem').filter({ hasText: 'audit_admin' })
async function menuItemText(page) {
  await page.getByRole('button', { name: 'Users', exact: true }).click()
  const item = presenterItem(page); await item.waitFor()
  const result = { text: await item.innerText(), disabled: await item.getAttribute('aria-disabled') === 'true' }
  await page.keyboard.press('Escape')
  return result
}
async function follow(page) {
  await page.getByRole('button', { name: 'Users', exact: true }).click()
  await presenterItem(page).click()
  assert.match((await menuItemText(page)).text, /Following/)
}
async function waitFollowOff(page) {
  for (let i = 0; i < 40; i++) {
    const item = await menuItemText(page)
    if (item.text.includes('Follow off')) { assert.equal(item.disabled, true); return }
    await sleep(100)
  }
  throw Error('Follower never saw Follow off')
}
// An existing follow pauses (it is not dropped) and can still be ended from the menu.
async function waitFollowPaused(page) {
  await followBar(page, 'blocked').waitFor()
  for (let i = 0; i < 40; i++) {
    const item = await menuItemText(page)
    if (item.text.includes('Paused')) { assert.equal(item.disabled, false); return }
    await sleep(100)
  }
  throw Error('Follower never saw Paused')
}
const monacoTop = page => page.evaluate(() => window.__followTest.editor.getScrollTop())
const markdownTop = page => page.evaluate(() => document.querySelector('.md-editor-body').scrollTop)
// WebKit reports a macOS user agent, so editors bind document start/end to Meta+Arrow there.
const docKey = async (page, end) => page.keyboard.press(await page.evaluate(() => /Macintosh|Mac OS X/.test(navigator.userAgent)) ? (end ? 'Meta+ArrowDown' : 'Meta+ArrowUp') : (end ? 'Control+End' : 'Control+Home'))
const canvasZoom = page => page.evaluate(() => window.__testCanvasApi.getAppState().zoom.value)

try {
  for (const [engine, type] of Object.entries({ chromium, firefox, webkit })) {
    if (process.env.ENGINE && process.env.ENGINE !== engine) continue
    const codeRoom = await seededRoom('Follow permission code', 'python')
    const markdownRoom = await seededRoom('Follow permission markdown', 'markdown')
    const browser = await type.launch()
    try {
      const pages = [], errors = []
      for (const token of [admin, peerToken]) {
        const context = await browser.newContext({ viewport: { width: 1280, height: 800 } })
        await context.addInitScript(token => { sessionStorage.setItem('sharecode-tab-auth', JSON.stringify({ state: { token }, version: 0 })); localStorage.setItem('i18nextLng', 'en') }, token)
        const page = await context.newPage(); pages.push(page)
        page.setDefaultTimeout(20000)
        page.on('pageerror', e => { errors.push(e.message); console.error(engine, 'PAGE ERROR', e.stack) })
      }
      const [presenter, follower] = pages
      const openCode = async (page, query = '') => {
        await page.goto('http://127.0.0.1:' + testPort(2) + '/room/' + codeRoom.id + query)
        if (!query) await page.waitForFunction(() => window.__followTest?.provider.synced && window.__followTest.editor.getModel().getLineCount() > 500)
      }

      // Code rooms (Monaco).
      for (const page of pages) await openCode(page)
      for (const page of pages) assert.equal(await allowFollow(page).isChecked(), true, 'Allow follow defaults on')
      await follow(follower)
      // The follow indicator lives in the status bar and never overlaps the editor.
      const [editorBox, barBox] = await Promise.all([
        follower.locator('.monaco-editor').boundingBox(),
        followBar(follower).boundingBox(),
      ])
      assert.ok(await follower.locator('.editor-statusbar .follow-indicator').count() === 1, 'follow indicator must sit inside the status bar')
      assert.ok(barBox.y >= editorBox.y + editorBox.height - 1, `follow indicator must not overlap the editor: ${JSON.stringify({ editorBox, barBox })}`)
      await presenter.evaluate(() => window.__followTest.editor.focus())
      await docKey(presenter, true)
      await follower.waitForFunction(() => window.__followTest.editor.getScrollTop() > 2000)
      await docKey(presenter, false)
      await follower.waitForFunction(() => window.__followTest.editor.getScrollTop() < 50)
      await allowFollow(presenter).click()
      assert.equal(await allowFollow(presenter).isChecked(), false)
      await waitFollowPaused(follower)
      await presenter.evaluate(() => window.__followTest.editor.focus())
      await docKey(presenter, true)
      await sleep(1000)
      assert.ok(await monacoTop(follower) < 50, 'blocked presenter must not move the follower')
      // The follower keeps free control of their own viewport.
      await follower.evaluate(() => window.__followTest.editor.setScrollTop(3000))
      await docKey(presenter, false)
      await sleep(800)
      assert.ok(Math.abs(await monacoTop(follower) - 3000) < 5)
      // Cross-view follow is blocked too; the follower can switch views while
      // paused without losing the follow, and returns when the presenter resumes.
      await presenter.getByRole('button', { name: 'Canvas', exact: true }).click()
      await presenter.waitForFunction(() => new URL(location.href).searchParams.get('view') === 'canvas')
      await sleep(1000)
      assert.notEqual(new URL(follower.url()).searchParams.get('view'), 'canvas')
      await follower.getByRole('button', { name: 'Canvas', exact: true }).click()
      await follower.waitForFunction(() => new URL(location.href).searchParams.get('view') === 'canvas')
      await followBar(follower, 'blocked').waitFor()
      // The preference persists and can be re-enabled. The paused follow finds
      // the reloaded presenter again and resumes by itself.
      await openCode(presenter)
      assert.equal(await allowFollow(presenter).isChecked(), false, 'preference persists across reloads')
      await waitFollowPaused(follower)
      await allowFollow(presenter).click()
      await followBar(follower).filter({ hasText: 'audit_admin' }).waitFor()
      await follower.waitForFunction(() => new URL(location.href).searchParams.get('view') === 'editor')
      assert.match((await menuItemText(follower)).text, /Following/)
      await presenter.evaluate(() => window.__followTest.editor.focus())
      await docKey(presenter, true)
      await follower.waitForFunction(() => window.__followTest.editor.getScrollTop() > 2000)
      // The follower's own reload keeps the follow and re-centres on the presenter.
      await openCode(follower)
      await followBar(follower).filter({ hasText: 'audit_admin' }).waitFor()
      await follower.waitForFunction(() => window.__followTest.editor.getScrollTop() > 2000)
      await docKey(presenter, false)
      await follower.waitForFunction(() => window.__followTest.editor.getScrollTop() < 50)
      // Multi-tab / fast-reconnect handoff: when the presenter opens a second
      // tab while the old socket is still alive, activity in the new tab takes over.
      const presenter2 = await presenter.context().newPage()
      presenter2.setDefaultTimeout(20000)
      try {
        await openCode(presenter2)
        await presenter2.evaluate(() => window.__followTest.editor.focus())
        await docKey(presenter2, true)
        await follower.waitForFunction(() => window.__followTest.editor.getScrollTop() > 2000)
      } finally { await presenter2.close() }
      await presenter.evaluate(() => window.__followTest.editor.focus())
      await docKey(presenter, false)
      await follower.waitForFunction(() => window.__followTest.editor.getScrollTop() < 50)
      // Only the follower ends a follow; an ended follow is not restored.
      await followBar(follower).getByRole('button', { name: 'Stop following', exact: true }).click()
      await follower.locator('.follow-indicator').waitFor({ state: 'hidden' })
      await openCode(follower)
      await sleep(500)
      assert.equal(await follower.locator('.follow-indicator').count(), 0, 'a stopped follow stays stopped after reload')
      assert.match((await menuItemText(follower)).text, /Follow$/)
      console.log('PASS', engine, 'code room: default on, follow, opt-out pauses follow and view switching, free control, persistence, automatic resume, follow survives follower reload')

      // Markdown rooms (Milkdown).
      for (const page of pages) {
        await page.goto('http://127.0.0.1:' + testPort(2) + '/room/' + markdownRoom.id)
        await page.waitForFunction(() => (document.querySelector('.ProseMirror')?.textContent ?? '').includes('line 300'))
      }
      await follow(follower)
      // The follow indicator sits in the status bar below the Markdown editor.
      const [mdBox, mdBarBox] = await Promise.all([
        follower.locator('.md-editor-body').boundingBox(),
        followBar(follower).boundingBox(),
      ])
      assert.ok(mdBarBox.y >= mdBox.y + mdBox.height - 1, `follow indicator must not overlap Markdown: ${JSON.stringify({ mdBox, mdBarBox })}`)
      // Clicking paragraphs moves the caret natively in every engine.
      await presenter.locator('.ProseMirror p').last().click()
      await follower.waitForFunction(() => document.querySelector('.md-editor-body').scrollTop > 1000)
      await presenter.locator('.ProseMirror p').first().click()
      await follower.waitForFunction(() => document.querySelector('.md-editor-body').scrollTop < 200)
      const followedTop = await markdownTop(follower)
      await allowFollow(presenter).click()
      await waitFollowPaused(follower)
      await presenter.locator('.ProseMirror p').last().click()
      await sleep(1000)
      assert.ok(Math.abs(await markdownTop(follower) - followedTop) < 5, 'blocked markdown presenter must not scroll the follower')
      await allowFollow(presenter).click()
      await followBar(follower).waitFor()
      // Toggling Allow follow does not steal Markdown focus, so the cursor stays intact and follower jumps immediately.
      await follower.waitForFunction(() => document.querySelector('.md-editor-body').scrollTop > 1000)
      console.log('PASS', engine, 'markdown room: follow, opt-out keeps follower in place, follow resumes')

      // Canvas (native Excalidraw follow).
      for (const page of pages) {
        await openCode(page, '?view=canvas')
        await page.waitForFunction(() => !!window.__testCanvasApi && document.querySelector('.excalidraw canvas'))
      }
      await follow(follower)
      await followBar(follower).waitFor()
      const [canvasBox, canvasBarBox] = await Promise.all([
        follower.locator('.excalidraw').boundingBox(),
        followBar(follower).boundingBox(),
      ])
      assert.ok(canvasBarBox.y >= canvasBox.y + canvasBox.height - 1, `follow indicator must not overlap Canvas: ${JSON.stringify({ canvasBox, canvasBarBox })}`)
      assert.equal(await follower.locator('.follow-mode').count(), 0, 'native Excalidraw follow mode stays off')
      let zoom = await canvasZoom(follower)
      await presenter.getByRole('button', { name: 'Zoom in', exact: true }).click()
      await wait(async () => Math.abs(await canvasZoom(follower) - zoom) > 0.01, 'canvas follower tracks presenter zoom')
      const sameZoom = async () => Math.abs(await canvasZoom(follower) - await canvasZoom(presenter)) < 0.01
      // Looking around does not end the follow; the next presenter move pulls the follower back.
      await follower.getByRole('button', { name: 'Zoom out', exact: true }).click()
      await sleep(400)
      assert.equal(await sameZoom(), false, 'the follower keeps its own camera until the presenter moves')
      assert.equal(await followBar(follower).count(), 1, 'looking around keeps following')
      await presenter.getByRole('button', { name: 'Zoom in', exact: true }).click()
      await wait(sameZoom, 'presenter move pulls the follower back')
      await allowFollow(presenter).click()
      await waitFollowPaused(follower)
      zoom = await canvasZoom(follower)
      await presenter.getByRole('button', { name: 'Zoom in', exact: true }).click()
      await sleep(1000)
      assert.equal(await canvasZoom(follower), zoom, 'blocked canvas presenter must not move the follower')
      // The paused follower navigates freely; resuming re-applies the presenter's camera.
      await follower.getByRole('button', { name: 'Zoom out', exact: true }).click()
      await wait(async () => await canvasZoom(follower) < zoom, 'paused follower zooms freely')
      await allowFollow(presenter).click()
      await followBar(follower).waitFor()
      await wait(sameZoom, 'resumed follow re-applies the presenter camera')
      // Avatars toggle the same follow; an opted-out presenter cannot be newly followed.
      const presenterAvatar = follower.locator('.UserList .Avatar').filter({ hasText: /^A$/ })
      await presenterAvatar.click()
      await follower.locator('.follow-indicator').waitFor({ state: 'hidden' })
      await allowFollow(presenter).click()
      await waitFollowOff(follower)
      await presenterAvatar.click()
      await sleep(500)
      assert.equal(await follower.locator('.follow-indicator').count(), 0, 'opted-out presenter cannot be newly followed')
      await allowFollow(presenter).click()
      console.log('PASS', engine, 'canvas: shared follow bar, look-around without unfollow, opt-out pauses and resumes, avatar toggle, blocked avatar follow')

      // Guests get no opt-out and stay followable, even when an account in the
      // same browser stored "Allow follow" off.
      const { shareLink } = await request(`/api/rooms/${codeRoom.id}/share-links`, 'POST', { canEdit: true }, admin)
      const guestContext = await browser.newContext({ viewport: { width: 1280, height: 800 } })
      try {
        await guestContext.addInitScript(() => {
          localStorage.setItem('i18nextLng', 'en')
          localStorage.setItem('settings-storage', JSON.stringify({ state: { timezone: 'Asia/Shanghai', allowFollow: false }, version: 0 }))
        })
        const guest = await guestContext.newPage(), guestName = 'follow_guest_' + engine
        guest.setDefaultTimeout(20000)
        guest.on('pageerror', e => { errors.push(e.message); console.error(engine, 'GUEST PAGE ERROR', e.stack) })
        await guest.goto('http://127.0.0.1:' + testPort(2) + '/s/' + shareLink.token)
        await guest.getByLabel('Display name', { exact: true }).fill(guestName)
        await guest.getByRole('button', { name: 'Join room', exact: true }).click()
        await guest.waitForURL('**/room/' + codeRoom.id + '*')
        await guest.waitForFunction(() => window.__followTest?.provider.synced && window.__followTest.editor.getModel().getLineCount() > 500)
        await guest.getByRole('button', { name: 'Users', exact: true }).waitFor()
        assert.equal(await allowFollow(guest).count(), 0, 'guests get no follow opt-out')
        await openCode(presenter)
        // The users list sits to the right of the font controls.
        const [fontBox, usersBox] = await Promise.all([
          presenter.getByRole('button', { name: 'Increase font size', exact: true }).boundingBox(),
          presenter.getByRole('button', { name: 'Users', exact: true }).boundingBox(),
        ])
        assert.ok(usersBox.x >= fontBox.x + fontBox.width, `users list must follow font controls: ${JSON.stringify({ fontBox, usersBox })}`)
        const guestItem = presenter.getByRole('menuitem').filter({ hasText: guestName })
        for (let i = 0; ; i++) {
          await presenter.getByRole('button', { name: 'Users', exact: true }).click()
          const listed = await guestItem.count() > 0
          const followable = listed && await guestItem.getAttribute('aria-disabled') !== 'true' && /Follow$/.test((await guestItem.innerText()).trim())
          if (followable) break
          await presenter.keyboard.press('Escape')
          if (i === 40) throw Error('Guest never listed as followable')
          await sleep(100)
        }
        await guestItem.click()
        await guest.evaluate(() => window.__followTest.editor.focus())
        await docKey(guest, true)
        await presenter.waitForFunction(() => window.__followTest.editor.getScrollTop() > 2000)
        assert.equal(await guest.evaluate(() => JSON.parse(localStorage.getItem('settings-storage')).state.allowFollow), false, 'stored opt-out is ignored for guests')
        await presenter.getByRole('button', { name: 'Users', exact: true }).click()
        await guestItem.click()
        await presenter.locator('.follow-indicator').waitFor({ state: 'hidden' })
        // A customer's follow survives reloading the page.
        await guest.getByRole('button', { name: 'Users', exact: true }).click()
        await guest.getByRole('menuitem').filter({ hasText: 'audit_admin' }).click()
        await followBar(guest).filter({ hasText: 'audit_admin' }).waitFor()
        await guest.reload()
        await guest.waitForFunction(() => window.__followTest?.provider.synced && window.__followTest.editor.getModel().getLineCount() > 500)
        await followBar(guest).filter({ hasText: 'audit_admin' }).waitFor()
        await presenter.evaluate(() => window.__followTest.editor.focus())
        await docKey(presenter, true)
        await guest.waitForFunction(() => window.__followTest.editor.getScrollTop() > 2000)
        await docKey(presenter, false)
        await guest.waitForFunction(() => window.__followTest.editor.getScrollTop() < 50)
        console.log('PASS', engine, 'guest: no opt-out toggle, followable despite a stored opt-out; users list right of font controls; guest follow survives reload')
      } finally { await guestContext.close() }

      assert.deepEqual(errors, [])
    } finally { await browser.close() }
  }
} finally { await web.close() }
