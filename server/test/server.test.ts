import { Database } from 'bun:sqlite'
import { afterEach, describe, expect, test } from 'bun:test'
import { mkdtempSync, readFileSync, rmSync, statSync, writeFileSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import { API_VERSION, MAX_PRIVATE_PAYLOAD, type AdmissionRequest, type Channel, type Member, type Message, type PrivateEvent, type Session, type User } from '../src/api.ts'
import {
  clientIp,
  CODE_MAX_ATTEMPTS,
  CODE_TTL,
  CODES_PER_EMAIL,
  CODES_PER_IP,
  hashToken,
  ipKey,
  LIMIT_WINDOW,
  PRIVATE_PER_USER,
  PRIVATE_WINDOW,
  VERIFICATIONS_PER_IP,
} from '../src/auth.ts'
import { loadConfig, normalizeEmail } from '../src/config.ts'
import { resendSender, type SendCode } from '../src/email.ts'
import { startServer } from '../src/server.ts'
import { MAX_PENDING, Store } from '../src/store.ts'
import { MAX_QUEUE } from '../src/stream.ts'

const ADMIN = 'boss@example.com'
const ANA = 'ana@example.com'
const LUIS = 'luis@example.com'
const STRANGER = 'nadie@example.com' // without access

const cleanups: (() => unknown)[] = []
afterEach(async () => {
  for (const cleanup of cleanups.splice(0).reverse()) await cleanup()
})

/** A real server, on a free port and with its own database. */
function setup({ heartbeatMs, sendCode, trusted_proxies = [] }: { heartbeatMs?: number; sendCode?: SendCode; trusted_proxies?: string[] } = {}) {
  const dir = mkdtempSync(join(tmpdir(), 'httchat-'))
  const db = join(dir, 'test with spaces.db')
  const logs: string[] = []
  const console: string[] = []
  let clock = Date.now()
  const server = startServer(
    { host: '127.0.0.1', port: 0, db, admin_email: ADMIN, dev: !sendCode, email_from: '', trusted_proxies },
    { log: (line) => logs.push(line), console: (line) => console.push(line), now: () => clock, heartbeatMs, sendCode },
  )
  for (const email of [ANA, LUIS]) server.store.decideAdmission(email, true, clock)
  cleanups.push(async () => {
    await server.stop()
    rmSync(dir, { recursive: true })
  })

  async function request(token: string, route: string, body?: unknown) {
    const [method, path] = route.split(' ') as [string, string]
    const headers: Record<string, string> = token ? { Authorization: `Bearer ${token}` } : {}
    const res = await fetch(server.url + path, { method, headers, body: body === undefined ? undefined : JSON.stringify(body) })
    return { status: res.status, body: await res.text() }
  }

  /** Makes a request, requires a status and returns the body. */
  async function call(status: number, token: string, route: string, body?: unknown): Promise<any> {
    const res = await request(token, route, body)
    if (res.status !== status) throw new Error(`${route}: status ${res.status}, expected ${status}: ${res.body}`)
    return res.body ? JSON.parse(res.body) : undefined
  }

  async function askCode(email: string): Promise<string> {
    const before = console.length
    await call(202, '', 'POST /v1/auth/code', { email })
    return nextCode(email, before)
  }

  /** The first code delivered to an email after a point of the console, which comes a bit after the answer. */
  async function nextCode(email: string, from: number): Promise<string> {
    for (let i = 0; i < 100; i++) {
      for (const line of console.slice(from)) {
        const match = /code for (\S+): (\d{6})/.exec(line)
        if (match?.[1] === email) return match[2]!
      }
      await Bun.sleep(5)
    }
    throw new Error(`no code for ${email}`)
  }

  const verify = (status: number, email: string, code: string) => call(status, '', 'POST /v1/auth/session', { email, code, device: 'test' })

  const login = async (email: string): Promise<string> => (await verify(200, email, await askCode(email))).token

  /** Logs in and picks an alias, which puts the user in #general. */
  async function join_(email: string, alias: string) {
    const token = await login(email)
    await call(200, token, 'PUT /v1/me/alias', { alias })
    return token
  }

  return {
    ...server,
    db,
    logs,
    console,
    request,
    call,
    askCode,
    nextCode,
    verify,
    login,
    join: join_,
    advance: (ms: number) => void (clock += ms),
    post: (token: string, channel: string, text: string) => call(201, token, `POST /v1/channels/${channel}/messages`, { text }),
    history: (token: string, channel = 'general'): Promise<Message[]> => call(200, token, `GET /v1/channels/${channel}/messages`),
    openStream: (token: string, after: number | null = 0) => openStream(server.url, token, after),
  }
}

type Events = { message: Message; channels: Channel[]; private: PrivateEvent; requests: AdmissionRequest[] }
type SseEvent = { event: keyof Events; id: string; data: any }

/** Opens an SSE stream and keeps what arrives until a test asks for it. */
async function openStream(url: string, token: string, after: number | null) {
  const abort = new AbortController()
  cleanups.push(() => abort.abort())
  const query = after === null ? '' : `?after=${after}`
  const res = await fetch(`${url}/v1/stream${query}`, { headers: { Authorization: `Bearer ${token}` }, signal: abort.signal })
  expect(res.status).toBe(200)
  expect(res.headers.get('content-type')).toStartWith('text/event-stream')

  const queue: SseEvent[] = []
  let ended = false
  let notify = () => {}
  let raw = ''
  void (async () => {
    const decoder = new TextDecoder()
    let pending = ''
    try {
      for await (const chunk of res.body!) {
        const part = decoder.decode(chunk, { stream: true })
        raw += part
        const blocks = (pending + part).split('\n\n')
        pending = blocks.pop()!
        for (const block of blocks) {
          const fields = Object.fromEntries(block.split('\n').map((line) => line.split(/: (.*)/, 2)))
          if (fields.event) queue.push({ event: fields.event, id: fields.id ?? '', data: JSON.parse(fields.data) })
        }
        notify()
      }
    } catch {}
    ended = true
    notify()
  })()

  /** The next event of a type. null if the server has cut the stream, 'nothing' if it does not arrive. */
  async function nextEvent(type: keyof Events, timeoutMs = 3000): Promise<SseEvent | null | 'nothing'> {
    const deadline = Date.now() + timeoutMs
    while (true) {
      const index = queue.findIndex(({ event }) => event === type)
      if (index >= 0) return queue.splice(index, 1)[0]!
      if (ended) return null
      const left = deadline - Date.now()
      if (left <= 0) return 'nothing'
      await Promise.race([new Promise<void>((resolve) => (notify = resolve)), Bun.sleep(left)])
    }
  }
  const next =
    <T extends keyof Events>(type: T) =>
    async (timeoutMs?: number): Promise<Events[T] | null | 'nothing'> => {
      const event = await nextEvent(type, timeoutMs)
      return event === null || event === 'nothing' ? event : event.data
    }
  return { next: next('message'), channels: next('channels'), private: next('private'), requests: next('requests'), nextEvent, raw: () => raw, close: () => abort.abort() }
}

const wrong = (code: string) => (code === '000000' ? '000001' : '000000')

describe('permissions', () => {
  test('nothing is accessible without a session', async () => {
    const s = setup()
    for (const token of ['', 'made-up']) {
      for (const route of [
        'GET /v1/me',
        'PUT /v1/me/alias',
        'GET /v1/sessions',
        'DELETE /v1/sessions/1',
        'POST /v1/auth/logout',
        'GET /v1/channels/general/messages',
        'POST /v1/channels/general/messages',
        'GET /v1/channels',
        'POST /v1/channels',
        'POST /v1/channels/general/join',
        'POST /v1/channels/general/leave',
        'GET /v1/channels/general/members',
        'PUT /v1/channels/general/members/ana',
        'DELETE /v1/channels/general/members/ana',
        'PUT /v1/channels/general/bans/ana',
        'DELETE /v1/channels/general/bans/ana',
        'DELETE /v1/channels/general/messages/1',
        'POST /v1/channels/general/read',
        'POST /v1/private/ana',
        'POST /v1/admissions',
        'GET /v1/stream?after=0',
      ]) {
        expect((await s.call(401, token, route)).error).toBe('unauthorized')
      }
    }
  })

  test('channels are not accessible without an alias', async () => {
    const s = setup()
    const token = await s.login(ANA)
    await s.call(403, token, 'GET /v1/channels/general/messages')
    await s.call(403, token, 'POST /v1/channels/general/messages', { text: 'hello' })
    await s.call(403, token, 'GET /v1/channels')
    await s.call(403, token, 'POST /v1/channels', { name: 'dev', private: false })
    await s.call(403, token, 'DELETE /v1/channels/general/messages/1')
    await s.call(403, token, 'POST /v1/channels/general/read', { id: 1 })
    await s.call(403, token, 'POST /v1/private/ana', {})
    await s.call(403, token, 'GET /v1/stream?after=0')
  })

  test('a non-member cannot read a private channel by any route', async () => {
    const s = setup()
    const ana = await s.join(ANA, 'ana')
    const luis = await s.join(LUIS, 'luis')
    const boss = await s.join(ADMIN, 'boss') // being the admin gives no access either
    const open = [await s.openStream(luis), await s.openStream(boss)]
    await s.call(201, ana, 'POST /v1/channels', { name: 'secret', private: true })
    const { id } = await s.post(ana, 'secret', 'members only')

    for (const token of [luis, boss]) {
      // Same error as for a missing channel, so it does not reveal that it exists.
      for (const [route, body] of [
        ['GET /v1/channels/NAME/messages'],
        ['GET /v1/channels/NAME/messages?limit=1'],
        ['POST /v1/channels/NAME/messages', { text: 'hello' }],
        ['POST /v1/channels/NAME/join'],
        ['POST /v1/channels/NAME/leave'],
        ['GET /v1/channels/NAME/members'],
        ['PUT /v1/channels/NAME/members/luis'],
        ['DELETE /v1/channels/NAME/members/ana'],
        ['PUT /v1/channels/NAME/bans/ana'],
        ['DELETE /v1/channels/NAME/bans/luis'],
        [`DELETE /v1/channels/NAME/messages/${id}`],
        ['POST /v1/channels/NAME/read', { id }],
      ] as const) {
        const hidden = await s.call(404, token, route.replace('NAME', 'secret'), body)
        const missing = await s.call(404, token, route.replace('NAME', 'missing'), body)
        expect(hidden).toEqual(missing)
      }
      const list: Channel[] = await s.call(200, token, 'GET /v1/channels')
      expect(list.map(({ name }) => name)).toEqual(['general'])
    }

    // Not through the open streams nor new ones: only #general gets through.
    await s.post(ana, 'general', 'for everyone')
    for (const stream of [...open, await s.openStream(luis), await s.openStream(boss)]) {
      expect(await stream.next()).toMatchObject({ channel: 'general', text: 'for everyone' })
      expect(stream.raw()).not.toMatch(/secret|members only/)
    }
    expect(await s.history(ana, 'secret')).toMatchObject([{ text: 'members only' }])
  })

  test('removing a member stops their reads even with the stream open', async () => {
    const s = setup({ heartbeatMs: 10_000 }) // so that a heartbeat cannot be what updates the list
    const ana = await s.join(ANA, 'ana')
    const luis = await s.join(LUIS, 'luis')
    await s.call(201, ana, 'POST /v1/channels', { name: 'dev', private: true })
    await s.call(204, ana, 'PUT /v1/channels/dev/members/luis')
    const stream = await s.openStream(luis)
    expect(await stream.channels()).toMatchObject([{ name: 'general' }, { name: 'dev', private: true, owner: 'ana', member: true }])
    await s.post(ana, 'dev', 'one')
    expect(await stream.next()).toMatchObject({ text: 'one' })

    await s.call(204, ana, 'DELETE /v1/channels/dev/members/luis')
    expect(await stream.channels()).toMatchObject([{ name: 'general' }])
    await s.post(ana, 'dev', 'two')
    expect(await stream.next(200)).toBe('nothing')
    await s.call(404, luis, 'GET /v1/channels/dev/messages')
    await s.call(404, luis, 'POST /v1/channels/dev/join')
    await s.call(404, luis, 'POST /v1/channels/dev/messages', { text: 'let me in' })
    expect(stream.raw()).not.toContain('two')
  })

  test('only the owner adds and removes people', async () => {
    const s = setup()
    const ana = await s.join(ANA, 'ana')
    const luis = await s.join(LUIS, 'luis')
    const boss = await s.join(ADMIN, 'boss')
    for (const isPrivate of [true, false]) {
      const channel = isPrivate ? 'closed' : 'open'
      await s.call(201, ana, 'POST /v1/channels', { name: channel, private: isPrivate })
      await s.call(204, ana, `PUT /v1/channels/${channel}/members/LUIS`)
      for (const route of ['PUT', 'DELETE'].flatMap((method) => ['boss', 'ana', 'nobody'].map((who) => `${method} /v1/channels/${channel}/members/${who}`))) {
        expect((await s.call(403, luis, route)).error).toBe('not_owner')
      }
      const members: Member[] = await s.call(200, luis, `GET /v1/channels/${channel}/members`)
      expect(members).toEqual([
        { alias: 'ana', owner: true, online: false },
        { alias: 'luis', owner: false, online: false },
      ])
      // The owner stays, or nobody could manage the channel.
      expect((await s.call(409, ana, `DELETE /v1/channels/${channel}/members/ana`)).error).toBe('owner_cannot_leave')
      expect((await s.call(409, ana, `POST /v1/channels/${channel}/leave`)).error).toBe('owner_cannot_leave')
      await s.call(404, ana, `PUT /v1/channels/${channel}/members/nobody`)
      await s.call(404, ana, `DELETE /v1/channels/${channel}/members/boss`)
    }
    // Nobody owns #general, so only the admin can remove people from it.
    await s.call(403, ana, 'DELETE /v1/channels/general/members/luis')
    await s.call(204, boss, 'DELETE /v1/channels/general/members/luis')
    // In the channels of others the admin can remove people, but not bring them in.
    await s.call(204, ana, 'PUT /v1/channels/closed/members/boss')
    await s.call(403, boss, 'PUT /v1/channels/closed/members/boss')
    await s.call(409, boss, 'DELETE /v1/channels/closed/members/ana')
    await s.call(204, boss, 'DELETE /v1/channels/closed/members/luis')
    await s.call(404, luis, 'GET /v1/channels/closed/messages')
  })

  test("other people's sessions cannot be seen or closed", async () => {
    const s = setup()
    const ana = await s.join(ANA, 'ana')
    const luis = await s.join(LUIS, 'luis')
    const sessions: Session[] = await s.call(200, ana, 'GET /v1/sessions')
    expect(sessions).toMatchObject([{ device: 'test', current: true }])
    await s.call(404, luis, `DELETE /v1/sessions/${sessions[0]!.id}`)
    await s.call(404, luis, 'DELETE /v1/sessions/x')
    await s.call(200, ana, 'GET /v1/me')
  })

  test('a blocked user loses the session and cannot log in again', async () => {
    const s = setup()
    const ana = await s.join(ANA, 'ana')
    const boss = await s.join(ADMIN, 'boss')
    const luis = await s.join(LUIS, 'luis')
    const stream = await s.openStream(ana)
    const code = await s.askCode(ANA)
    const block = (status: number, token: string, alias: string, accept = false) =>
      s.call(status, token, 'POST /v1/admissions', { alias, accept })

    for (const token of [ana, luis]) {
      for (const alias of ['ana', 'boss', 'nobody']) await block(403, token, alias)
    }
    await block(404, boss, 'nobody')
    await block(400, boss, 'boss')
    await s.call(200, ana, 'GET /v1/me')

    await block(204, boss, 'ANA')
    expect(await stream.next()).toBeNull()
    await s.call(401, ana, 'GET /v1/me')
    await s.verify(401, ANA, code) // asked for while they still had access
    await s.call(200, luis, 'GET /v1/me')

    await block(204, boss, 'ana', true)
    const { token, user } = await s.verify(200, ANA, await s.askCode(ANA))
    expect(user).toEqual({ alias: 'ana', admin: false })
    expect(await s.history(token)).toEqual([]) // still in their channels
  })
})

describe('moderation', () => {
  /** #dev belongs to ana, and everyone is in it. The admin is boss. */
  async function setupChannel(isPrivate = false) {
    const s = setup({ heartbeatMs: 10_000 })
    s.store.decideAdmission(STRANGER, true, 0)
    const [ana, luis, eva, boss] = [await s.join(ANA, 'ana'), await s.join(LUIS, 'luis'), await s.join(STRANGER, 'eva'), await s.join(ADMIN, 'boss')]
    await s.call(201, ana, 'POST /v1/channels', { name: 'dev', private: isPrivate })
    for (const alias of ['luis', 'eva', 'boss']) await s.call(204, ana, `PUT /v1/channels/dev/members/${alias}`)
    const remove = (status: number, token: string, id: number, channel = 'dev') =>
      s.call(status, token, `DELETE /v1/channels/${channel}/messages/${id}`)
    const texts = async (token: string, channel = 'dev') => (await s.history(token, channel)).map(({ text }) => text)
    return { ...s, ana, luis, eva, boss, remove, texts }
  }

  test('a message is deleted by its author, the owner of the channel or the admin, and by nobody else', async () => {
    const s = await setupChannel()
    const ids: number[] = []
    for (const text of ['own', 'owner', 'admin', 'kept']) ids.push((await s.post(s.luis, 'dev', text)).id)
    for (const id of ids) expect((await s.remove(403, s.eva, id)).error).toBe('not_owner')
    await s.remove(204, s.luis, ids[0]!)
    await s.remove(204, s.ana, ids[1]!)
    await s.remove(204, s.boss, ids[2]!)
    expect(await s.texts(s.eva)).toEqual(['kept'])

    // Owning a channel gives nothing in the others.
    const { id } = await s.post(s.luis, 'general', 'elsewhere')
    await s.remove(403, s.ana, id, 'general')
    await s.remove(404, s.ana, id, 'dev')
    await s.remove(204, s.boss, id, 'general')

    // Already deleted, the notice that it was deleted, never existed.
    const last = s.store.lastMessageId()
    for (const missing of [ids[0]!, ids[3]! + 1, last, last + 1]) await s.remove(404, s.boss, missing)
    for (const bad of ['x', '0', '-1', '1.5']) await s.call(400, s.boss, `DELETE /v1/channels/dev/messages/${bad}`)
    // Someone who is not in the channel any more cannot touch what they wrote there.
    await s.call(204, s.luis, 'POST /v1/channels/dev/leave')
    await s.remove(404, s.luis, ids[3]!)
    expect(await s.texts(s.ana)).toEqual(['kept'])
  })

  test('a deletion reaches whoever is connected and whoever comes back, without the text', async () => {
    const s = await setupChannel(true)
    s.store.decideAdmission('out@example.com', true, 0)
    const outsider = await s.openStream(await s.join('out@example.com', 'out'))
    const open = await s.openStream(s.eva)
    const { id } = await s.post(s.luis, 'dev', 'regrettable')
    expect(await open.next()).toMatchObject({ id, text: 'regrettable' })
    await s.remove(204, s.ana, id)
    const notice = { id: id + 1, channel: 'dev', alias: 'ana', text: '', deletes: id }
    expect(await open.next()).toMatchObject(notice)
    const back = await s.openStream(s.eva, id)
    expect(await back.next()).toMatchObject(notice)
    // Whoever missed both does not get the text either.
    const late = await s.openStream(s.boss, 0)
    expect(await late.next()).toMatchObject(notice)
    expect(late.raw()).not.toContain('regrettable')
    expect(await s.texts(s.eva)).toEqual([])

    await s.post(s.luis, 'general', 'for everyone')
    expect(await outsider.next()).toMatchObject({ text: 'for everyone' })
    expect(outsider.raw()).not.toMatch(/deletes|dev/)
  })

  test('the text of a deleted message does not stay in the database files', async () => {
    const s = await setupChannel()
    const files = () => ['', '-wal'].map((suffix) => readFileSync(s.db + suffix, 'latin1')).join('')
    const text = `${'.'.repeat(500)}regrettable${'.'.repeat(500)}`
    const { id } = await s.post(s.luis, 'dev', text)
    const other = await s.post(s.luis, 'dev', text)
    await s.post(s.luis, 'dev', 'kept')
    s.store.db.run('PRAGMA wal_checkpoint') // so that it is in the main file too
    expect(readFileSync(s.db, 'latin1')).toContain('regrettable')
    await s.remove(204, s.luis, other.id)

    // Someone is making a backup: it has to wait, but the server does not.
    await s.post(s.luis, 'dev', 'another write')
    const backup = new Database(s.db)
    backup.run('BEGIN')
    backup.query('SELECT count(*) FROM messages').get()
    const start = performance.now()
    await s.remove(204, s.luis, id)
    expect(performance.now() - start).toBeLessThan(1000)
    expect(files()).toContain('regrettable')
    backup.run('COMMIT')
    backup.close()
    for (let i = 0; i < 40 && files().includes('regrettable'); i++) await Bun.sleep(50)
    expect(files()).not.toContain('regrettable')
    expect(files()).toContain('kept')
    // The SQLite of macOS overwrites what is deleted by default, and others do not.
    expect(s.store.db.query('PRAGMA secure_delete').get()).toEqual({ secure_delete: 1 })
  })

  test('someone who is banned cannot come back until it is lifted', async () => {
    for (const isPrivate of [false, true]) {
      const s = await setupChannel(isPrivate)
      const stream = await s.openStream(s.luis)
      expect(await stream.channels()).toHaveLength(2)
      for (const who of [s.ana, s.boss]) {
        await s.call(204, who, 'PUT /v1/channels/dev/bans/LUIS')
        expect(await stream.channels()).toMatchObject([{ name: 'general' }])
        await s.post(s.ana, 'dev', 'without luis')
        await s.call(404, s.luis, 'GET /v1/channels/dev/messages')
        // A private channel does not admit that it exists.
        const refused = await s.call(isPrivate ? 404 : 403, s.luis, 'POST /v1/channels/dev/join')
        expect(refused.error).toBe(isPrivate ? 'not_found' : 'banned')
        expect(await stream.channels(50)).toBe('nothing')
        // An invitation from the owner lifts it.
        await s.call(204, s.ana, 'PUT /v1/channels/dev/members/luis')
        expect(await stream.channels()).toHaveLength(2)
        await s.call(204, s.luis, 'POST /v1/channels/dev/join')
      }
      expect(stream.raw()).not.toContain('without luis')

      // Also for someone who is not in. Lifting it does not bring them back by itself.
      await s.call(204, s.luis, 'POST /v1/channels/dev/leave')
      await s.call(204, s.boss, 'PUT /v1/channels/dev/bans/luis')
      await s.call(isPrivate ? 404 : 403, s.luis, 'POST /v1/channels/dev/join')
      await s.call(204, s.boss, 'DELETE /v1/channels/dev/bans/luis')
      await s.call(404, s.luis, 'GET /v1/channels/dev/messages')
      await s.call(isPrivate ? 404 : 204, s.luis, 'POST /v1/channels/dev/join')
    }
  })

  test('only the owner and the admin ban, and nobody bans them', async () => {
    const s = await setupChannel()
    for (const method of ['PUT', 'DELETE']) {
      for (const alias of ['luis', 'ana', 'boss', 'eva', 'nobody']) {
        expect((await s.call(403, s.eva, `${method} /v1/channels/dev/bans/${alias}`)).error).toBe('not_owner')
      }
      await s.call(403, s.ana, `${method} /v1/channels/general/bans/luis`)
      await s.call(404, s.ana, `${method} /v1/channels/dev/bans/nobody`)
    }
    await s.call(400, s.ana, 'PUT /v1/channels/dev/bans/boss')
    for (const who of [s.ana, s.boss]) await s.call(409, who, 'PUT /v1/channels/dev/bans/ana')
    const members: Member[] = await s.call(200, s.eva, 'GET /v1/channels/dev/members')
    expect(members.map(({ alias }) => alias)).toEqual(['ana', 'boss', 'eva', 'luis'])

    await s.call(204, s.boss, 'PUT /v1/channels/general/bans/luis')
    await s.call(403, s.luis, 'POST /v1/channels/general/join')
    // A ban is for a single channel.
    await s.call(200, s.luis, 'GET /v1/channels/dev/messages')
    await s.call(204, s.luis, 'POST /v1/channels/dev/leave')
    await s.call(204, s.luis, 'POST /v1/channels/dev/join')
  })
})

describe('read marks', () => {
  const marks = (channels: unknown) => Object.fromEntries((channels as Channel[]).map(({ name, last_read }) => [name, last_read]))

  test('they reach the other devices of that person, and nobody else', async () => {
    const s = setup({ heartbeatMs: 10_000 })
    const ana = await s.join(ANA, 'ana')
    const luis = await s.join(LUIS, 'luis')
    const other = await s.openStream(await s.login(LUIS))
    const anaStream = await s.openStream(ana)
    expect(marks(await other.channels())).toEqual({ general: 0 })
    await anaStream.channels()
    for (let i = 0; i < 3; i++) await s.post(ana, 'general', String(i))

    const read = (status: number, id: unknown) => s.call(status, luis, 'POST /v1/channels/general/read', { id })
    await read(204, 2)
    expect(marks(await other.channels())).toEqual({ general: 2 })
    expect(marks(await s.call(200, luis, 'GET /v1/channels'))).toEqual({ general: 2 })
    await read(204, 1) // it never goes back
    expect(await other.channels(50)).toBe('nothing')
    await read(204, 1000) // nor past the last message, which would hide the next ones
    expect(marks(await other.channels())).toEqual({ general: 3 })
    for (const id of [0, -1, 1.5, 'x', undefined]) await read(400, id)
    expect(await anaStream.channels(50)).toBe('nothing')
    expect(marks(await s.call(200, ana, 'GET /v1/channels'))).toEqual({ general: 0 })
  })

  test('what was said before joining is not unread', async () => {
    const s = setup()
    const ana = await s.join(ANA, 'ana')
    await s.call(201, ana, 'POST /v1/channels', { name: 'dev', private: false })
    for (let i = 0; i < 3; i++) await s.post(ana, 'dev', String(i))
    const luis = await s.join(LUIS, 'luis')
    expect(marks(await s.call(200, luis, 'GET /v1/channels'))).toEqual({ general: 3, dev: 0 })
    await s.call(404, luis, 'POST /v1/channels/dev/read', { id: 1 })
    await s.call(204, luis, 'POST /v1/channels/dev/join')
    await s.post(ana, 'dev', 'new')
    await s.call(204, luis, 'POST /v1/channels/dev/join') // joining twice changes nothing
    expect(marks(await s.call(200, luis, 'GET /v1/channels'))).toEqual({ general: 3, dev: 3 })
  })
})

describe('admissions', () => {
  const decide = (s: ReturnType<typeof setup>, token: string, email: string, accept: boolean) =>
    s.call(204, token, 'POST /v1/admissions', { email, accept })

  test('the admin sees who wants to join, and accepting them sends their code', async () => {
    const s = setup()
    const boss = await s.join(ADMIN, 'boss')
    const ana = await s.join(ANA, 'ana')
    const [bossStream, anaStream] = [await s.openStream(boss), await s.openStream(ana)]
    const before = s.console.length

    // The same answer for everyone: it does not reveal who has access.
    const denied = await s.request('', 'POST /v1/auth/code', { email: STRANGER })
    expect(await bossStream.requests()).toMatchObject([{ email: STRANGER }])
    expect(await s.request('', 'POST /v1/auth/code', { email: LUIS })).toEqual(denied)
    await s.nextCode(LUIS, before)
    expect(s.console.join('\n')).not.toContain(STRANGER)

    // Asking again does not bother the admin twice.
    await s.call(202, '', 'POST /v1/auth/code', { email: STRANGER })
    expect(await bossStream.requests(100)).toBe('nothing')

    await decide(s, boss, STRANGER, true)
    expect(await bossStream.requests()).toEqual([])
    await s.verify(200, STRANGER, await s.nextCode(STRANGER, before))
    expect(anaStream.raw()).not.toMatch(/requests|@/)
    expect(s.logs.join('\n')).not.toContain('@')
  })

  test('nobody else can decide, not even about themselves', async () => {
    const s = setup()
    const ana = await s.join(ANA, 'ana')
    await s.call(202, '', 'POST /v1/auth/code', { email: STRANGER })
    for (const email of [STRANGER, ANA, LUIS]) {
      for (const accept of [true, false]) {
        expect((await s.call(403, ana, 'POST /v1/admissions', { email, accept })).error).toBe('not_admin')
      }
    }
    expect(s.store.isAccepted(STRANGER)).toBe(false)
    expect(s.store.isAccepted(LUIS)).toBe(true)
    // Someone who stops being the admin stops seeing the requests.
    const boss = await s.join(ADMIN, 'boss')
    s.store.syncAdmin('other@example.com')
    const stream = await s.openStream(boss)
    await stream.channels()
    expect(await stream.requests(100)).toBe('nothing')
    await s.call(403, boss, 'POST /v1/admissions', { email: STRANGER, accept: true })
  })

  test('a code does not work without access, even with the right number', async () => {
    const s = setup()
    const code = await s.askCode(LUIS)
    s.store.decideAdmission(LUIS, false, Date.now())
    await s.verify(401, LUIS, code)
  })

  test('declining closes the sessions, and can be undone', async () => {
    const s = setup({ heartbeatMs: 10_000 })
    const boss = await s.join(ADMIN, 'boss')
    const luis = await s.join(LUIS, 'luis')
    const ana = await s.join(ANA, 'ana')
    const stream = await s.openStream(luis)
    await stream.channels()
    const bossStream = await s.openStream(boss)
    await decide(s, boss, ' LUIS@example.com ', false)
    expect(await stream.requests()).toBeNull() // cut
    await s.call(401, luis, 'GET /v1/me')
    await s.call(200, ana, 'GET /v1/me')
    // Once declined, asking does not show up again.
    const before = s.console.length
    await s.call(202, '', 'POST /v1/auth/code', { email: LUIS })
    expect(await bossStream.requests(100)).toBe('nothing')
    expect(s.console.length).toBe(before)

    await decide(s, boss, LUIS, true)
    expect(s.console.length).toBe(before) // they were not waiting, so no code is sent
    await s.login(LUIS)
  })

  test('invalid decisions', async () => {
    const s = setup()
    const boss = await s.join(ADMIN, 'boss')
    for (const body of [{}, { email: 'x', accept: true }, { email: LUIS }, { email: LUIS, accept: 'no' }, { email: ADMIN, accept: false }]) {
      await s.call(400, boss, 'POST /v1/admissions', body)
    }
    await s.login(ADMIN)
  })

  test('the admin cannot be flooded', () => {
    const { store } = setup()
    const results = Array.from({ length: MAX_PENDING + 5 }, (_, i) => store.requestAdmission(`x${i}@example.com`, i))
    expect(results.filter(Boolean)).toHaveLength(MAX_PENDING)
    expect(store.pendingAdmissions()).toHaveLength(MAX_PENDING)
    store.decideAdmission('x0@example.com', false, 0)
    expect(store.requestAdmission('late@example.com', 0)).toBe(true)
  })

  test('a database from an older version keeps who has access and who does not', async () => {
    for (const version of [1, 2]) {
      const s = setup()
      s.store.decideAdmission(STRANGER, true, 0)
      const [ana, luis] = [await s.join(ANA, 'ana'), await s.join(LUIS, 'luis')]
      await s.join(STRANGER, 'eva')
      await s.post(ana, 'general', 'old')
      const old = new Database(s.db)
      for (const sql of [
        'DROP TABLE channel_bans',
        'ALTER TABLE messages DROP COLUMN deletes',
        'ALTER TABLE users ADD COLUMN blocked INTEGER NOT NULL DEFAULT 0',
        `UPDATE users SET blocked = 1 WHERE alias IN ('luis', 'eva')`,
        version === 1 ? 'DROP TABLE admissions' : `DELETE FROM admissions WHERE email = '${STRANGER}'`,
        `PRAGMA user_version = ${version}`,
      ]) {
        old.run(sql)
      }
      old.close()
      const store = new Store(s.db)
      expect([ANA, LUIS, STRANGER].map((email) => store.isAccepted(email))).toEqual([true, false, false])
      expect([ana, luis].map((token) => store.authenticate(hashToken(token), 0)?.alias)).toEqual(['ana', undefined])
      store.requestAdmission(STRANGER, 0)
      expect(store.pendingAdmissions()).toEqual([]) // already declined
      // Nobody knew what had been read, so it starts as if everything was.
      const { userId } = store.findUser('ana')!
      expect(store.memberChannels(userId)).toMatchObject([{ name: 'general', last_read: 1 }])
      expect(store.history(userId, 'general', 10)).toMatchObject([{ text: 'old' }])
      store.close()
    }
  })
})

describe('login', () => {

  test('five attempts per code', async () => {
    const s = setup()
    let code = await s.askCode(ANA)
    for (let i = 0; i < CODE_MAX_ATTEMPTS; i++) await s.verify(401, ANA, wrong(code))
    await s.verify(401, ANA, code)

    // A new code works again, even on the fifth attempt.
    code = await s.askCode(ANA)
    for (let i = 0; i < CODE_MAX_ATTEMPTS - 1; i++) await s.verify(401, ANA, wrong(code))
    await s.verify(200, ' ANA@example.com ', code)
  })

  test('a code expires and is replaced by the next one', async () => {
    const s = setup()
    const old = await s.askCode(ANA)
    const code = await s.askCode(ANA)
    if (old !== code) await s.verify(401, ANA, old) // they match once in a million
    s.advance(CODE_TTL)
    await s.verify(401, ANA, code)
  })

  test('a code opens a single session, even with simultaneous requests', async () => {
    const s = setup()
    const code = await s.askCode(ANA)
    const all = await Promise.all(
      Array.from({ length: CODE_MAX_ATTEMPTS }, () => s.request('', 'POST /v1/auth/session', { email: ANA, code })),
    )
    expect(all.filter((res) => res.status === 200)).toHaveLength(1)
  })

  test('code requests are limited per email and per IP', async () => {
    const s = setup()
    for (const email of [ANA, STRANGER]) {
      const variants = [email, email.toUpperCase(), ` ${email}`] // they share a limit
      for (let i = 0; i < CODES_PER_EMAIL; i++) await s.call(202, '', 'POST /v1/auth/code', { email: variants[i % 3] })
      await s.call(429, '', 'POST /v1/auth/code', { email })
    }
    const used = 2 * (CODES_PER_EMAIL + 1)
    for (let i = used; i < CODES_PER_IP; i++) await s.call(202, '', 'POST /v1/auth/code', { email: `x${i}@example.com` })
    await s.call(429, '', 'POST /v1/auth/code', { email: LUIS })
    s.advance(LIMIT_WINDOW)
    await s.call(202, '', 'POST /v1/auth/code', { email: ANA })
  })

  test('verifications are limited per IP', async () => {
    const s = setup()
    for (let i = 0; i < VERIFICATIONS_PER_IP; i++) await s.verify(401, ANA, '000000')
    await s.verify(429, ANA, '000000')
  })

  test('behind a proxy, limits apply to each client', async () => {
    for (const trusted of [true, false]) {
      const s = setup({ trusted_proxies: [trusted ? '127.0.0.1' : '192.0.2.1'] })
      const attempt = async (forwardedFor: string) => {
        const body = JSON.stringify({ email: ANA, code: '000000' })
        return (await fetch(`${s.url}/v1/auth/session`, { method: 'POST', headers: { 'X-Forwarded-For': forwardedFor }, body })).status
      }
      // What the client adds to the header comes before what the proxy has seen.
      for (let i = 0; i < VERIFICATIONS_PER_IP; i++) expect(await attempt(`203.0.113.${i}, 198.51.100.1`)).toBe(401)
      expect(await attempt('198.51.100.1')).toBe(429)
      // Without a proxy of ours the header is worth nothing, so this one is limited too.
      expect(await attempt('198.51.100.2')).toBe(trusted ? 401 : 429)
    }
  })

  test('aliases are unique, case-insensitive and permanent', async () => {
    const s = setup()
    const ana = await s.login(ANA)
    const luis = await s.login(LUIS) // two accounts without an alias at once
    for (const alias of ['', 'a', 'with space', 'ána', 'x\x1b[31m', 'ana\n', 'a'.repeat(21), 7]) {
      await s.call(400, ana, 'PUT /v1/me/alias', { alias })
    }
    await s.call(200, ana, 'PUT /v1/me/alias', { alias: 'Ana' })
    expect((await s.call(409, luis, 'PUT /v1/me/alias', { alias: 'aNA' })).error).toBe('alias_taken')
    expect((await s.call(409, ana, 'PUT /v1/me/alias', { alias: 'Other' })).error).toBe('alias_already_set')
  })

  test('the admin comes from the configuration', async () => {
    const s = setup()
    const isAdmin = async (token: string) => ((await s.call(200, token, 'GET /v1/me')) as User).admin
    const boss = await s.login(ADMIN)
    const ana = await s.login(ANA)
    expect([await isAdmin(boss), await isAdmin(ana)]).toEqual([true, false])
    s.store.syncAdmin(ANA) // what happens when starting with another admin_email
    expect([await isAdmin(boss), await isAdmin(ana)]).toEqual([false, true])
  })
})

describe('channels', () => {
  test('creating, joining and leaving', async () => {
    const s = setup()
    const ana = await s.join(ANA, 'ana')
    const luis = await s.join(LUIS, 'luis')
    const stream = await s.openStream(luis)
    const names = async () => ((await stream.channels()) as Channel[]).map(({ name }) => name)
    expect(await names()).toEqual(['general'])

    await s.call(201, ana, 'POST /v1/channels', { name: 'dev', private: false })
    expect(await s.call(200, luis, 'GET /v1/channels')).toEqual([
      { name: 'general', private: false, owner: '', member: true, last_read: 0 },
      { name: 'dev', private: false, owner: 'ana', member: false, last_read: 0 },
    ])
    await s.call(404, luis, 'GET /v1/channels/dev/messages') // public, but it has to be joined first
    await s.call(404, luis, 'GET /v1/channels/dev/members')

    for (let i = 0; i < 2; i++) await s.call(204, luis, 'POST /v1/channels/dev/join')
    expect(await names()).toEqual(['general', 'dev'])
    await s.post(luis, 'dev', 'hi')
    expect(await s.history(ana, 'dev')).toMatchObject([{ alias: 'luis', text: 'hi' }])

    await s.call(204, luis, 'POST /v1/channels/dev/leave')
    expect(await names()).toEqual(['general'])
    await s.call(404, luis, 'GET /v1/channels/dev/messages')
    await s.call(404, luis, 'POST /v1/channels/dev/leave')
    await s.call(404, luis, 'POST /v1/channels/missing/join')
  })

  test('names', async () => {
    const s = setup()
    const ana = await s.join(ANA, 'ana')
    for (const name of ['', 'a', 'Dev', 'two words', 'ñu', 'a/b', '../me', 'dev\n', 'a'.repeat(31), 7]) {
      await s.call(400, ana, 'POST /v1/channels', { name, private: false })
    }
    // Forgetting to say that it is private must not create a public one.
    for (const body of [{ name: 'dev' }, { name: 'dev', private: 'yes' }]) await s.call(400, ana, 'POST /v1/channels', body)
    await s.call(201, ana, 'POST /v1/channels', { name: 'dev', private: true })
    for (const name of ['dev', 'general']) {
      expect((await s.call(409, ana, 'POST /v1/channels', { name, private: false })).error).toBe('channel_taken')
    }
  })

  test('joining a channel does not replay its history through the stream', async () => {
    const s = setup()
    const ana = await s.join(ANA, 'ana')
    const luis = await s.join(LUIS, 'luis')
    await s.call(201, ana, 'POST /v1/channels', { name: 'dev', private: true })
    const stream = await s.openStream(luis)
    await stream.channels()
    for (let i = 0; i < 3; i++) await s.post(ana, 'dev', `old ${i}`)
    await s.call(204, ana, 'PUT /v1/channels/dev/members/luis')
    const joined = await stream.nextEvent('channels')
    await s.post(ana, 'dev', 'new')
    expect(await stream.next()).toMatchObject({ text: 'new' })
    expect(joined).toMatchObject({ id: '3' })
    expect(await s.history(luis, 'dev')).toHaveLength(4)
  })
})

describe('private conversations', () => {
  const id = 'A'.repeat(22)
  const event = (kind: string, payload = '') => ({ conversation: id, kind, payload })

  test('events reach only the other person, on all their clients, signed by the server', async () => {
    const s = setup()
    const ana = await s.join(ANA, 'ana')
    const luis = await s.join(LUIS, 'Luis')
    const boss = await s.join(ADMIN, 'boss')
    const [one, two] = [await s.openStream(luis), await s.openStream(luis)]
    const others = [await s.openStream(ana), await s.openStream(boss)]
    await s.call(202, ana, 'POST /v1/private/luis', { ...event('open', 'cGF5'), from: 'boss' })
    for (const stream of [one, two]) {
      expect(await stream.private()).toEqual({ from: 'ana', conversation: id, kind: 'open', payload: 'cGF5' })
    }
    for (const stream of others) expect(await stream.private(100)).toBe('nothing')
    const members: Member[] = await s.call(200, ana, 'GET /v1/channels/general/members')
    expect(members.every(({ online }) => online)).toBe(true)
  })

  test('nothing is sent if the other person is not connected', async () => {
    const s = setup({ heartbeatMs: 10_000 })
    const ana = await s.join(ANA, 'ana')
    const luis = await s.join(LUIS, 'luis')
    expect((await s.call(409, ana, 'POST /v1/private/luis', event('open'))).error).toBe('offline')
    const stream = await s.openStream(luis)
    expect(await stream.private(100)).toBe('nothing') // it was not kept for later either
    stream.close()
    for (let i = 0; i < 100 && s.hub.size > 0; i++) await Bun.sleep(10)
    await s.call(409, ana, 'POST /v1/private/luis', event('open'))
  })

  test('a closed session gets nothing that was waiting for it', async () => {
    const s = setup()
    const ana = await s.join(ANA, 'ana')
    const luis = await s.join(LUIS, 'luis')
    const stream = await s.openStream(luis)
    await stream.channels()
    const { userId } = s.store.findUser('luis')!
    // Both in the same tick, so the stream has not had time to send it.
    s.store.db.run('DELETE FROM sessions WHERE user_id = ?', [userId])
    s.hub.send(userId, { from: 'ana', conversation: id, kind: 'message', payload: 'bGF0ZQ' })
    expect(await stream.private()).toBeNull()
    expect(stream.raw()).not.toContain('bGF0ZQ')
    await s.call(200, ana, 'GET /v1/me')
  })

  test('invalid events', async () => {
    const s = setup()
    const ana = await s.join(ANA, 'ana')
    const luis = await s.join(LUIS, 'luis')
    await s.openStream(ana)
    const stream = await s.openStream(luis)
    for (const bad of [
      {},
      event('other'),
      { ...event('open'), conversation: 'short' },
      { ...event('open'), conversation: `${'A'.repeat(21)}\n` },
      event('message', 'not base64!'),
      event('message', 'A'.repeat(MAX_PRIVATE_PAYLOAD + 1)),
      { ...event('message'), payload: 7, kind: ['message'] },
    ]) {
      await s.call(400, ana, 'POST /v1/private/luis', bad)
    }
    await s.call(400, ana, 'POST /v1/private/ANA', event('open')) // oneself
    await s.call(404, ana, 'POST /v1/private/nobody', event('open'))
    await s.call(202, ana, 'POST /v1/private/luis', event('message', 'A'.repeat(MAX_PRIVATE_PAYLOAD)))
    expect(await stream.private()).toMatchObject({ kind: 'message' })
    expect(await stream.private(100)).toBe('nothing')
  })

  test('they are limited per user, and a client that does not read cannot fill the memory', async () => {
    const s = setup()
    const ana = await s.join(ANA, 'ana')
    const luis = await s.join(LUIS, 'luis')
    await s.openStream(luis)
    for (let i = 0; i < PRIVATE_PER_USER; i++) await s.call(202, ana, 'POST /v1/private/luis', event('close'))
    await s.call(429, ana, 'POST /v1/private/luis', event('close'))
    s.advance(PRIVATE_WINDOW)
    await s.call(202, ana, 'POST /v1/private/luis', event('close'))

    const { queue } = s.hub.connect(999, () => {})
    const sent = Array.from({ length: MAX_QUEUE + 5 }, () => s.hub.send(999, { from: 'ana', conversation: id, kind: 'close', payload: '' }))
    expect(sent.filter(Boolean)).toHaveLength(MAX_QUEUE)
    expect(queue).toHaveLength(MAX_QUEUE)
  })

  test('they do not move the point where the stream resumes', async () => {
    const s = setup()
    const ana = await s.join(ANA, 'ana')
    const luis = await s.join(LUIS, 'luis')
    const stream = await s.openStream(luis)
    await s.call(202, ana, 'POST /v1/private/luis', event('open'))
    expect(await stream.nextEvent('private')).toMatchObject({ id: '' })
  })
})

describe('messages', () => {
  test('history', async () => {
    const s = setup()
    const ana = await s.join(ANA, 'ana')
    expect(await s.history(ana)).toEqual([])
    for (let i = 0; i < 5; i++) await s.post(ana, 'general', String(i))
    const last: Message[] = await s.call(200, ana, 'GET /v1/channels/general/messages?limit=2')
    expect(last).toMatchObject([
      { text: '3', alias: 'ana', channel: 'general' },
      { text: '4', alias: 'ana', channel: 'general' },
    ])
    for (const limit of ['0', '-1', '201', 'x', '']) await s.call(400, ana, `GET /v1/channels/general/messages?limit=${limit}`)
  })

  test('invalid messages', async () => {
    const s = setup()
    const ana = await s.join(ANA, 'ana')
    for (const text of ['', ' \n\t', 'ñ'.repeat(4001), 7, undefined]) {
      await s.call(400, ana, 'POST /v1/channels/general/messages', { text })
    }
    expect((await s.request(ana, 'POST /v1/channels/general/messages', { text: 'a'.repeat(100_000) })).status).toBe(413)
    await s.post(ana, 'general', '🙂'.repeat(4000))
    expect(await s.history(ana)).toHaveLength(1)
  })

  test('the stream resumes without losing or repeating anything', async () => {
    const s = setup()
    const ana = await s.join(ANA, 'ana')
    const before = 210 // more than one batch
    const during = 50
    const { userId } = s.store.db.query<{ userId: number }, []>('SELECT id AS userId FROM users').get()!
    for (let i = 0; i < before; i++) s.store.addMessage(userId, 'general', String(i), Date.now())
    const stream = await s.openStream(ana, 3)
    // Writes happening while the stream catches up.
    const writes = Promise.all(Array.from({ length: during }, () => s.post(ana, 'general', 'x')))
    for (let id = 4; id <= before + during; id++) expect(await stream.next()).toMatchObject({ id })
    await writes
    expect(await stream.next(100)).toBe('nothing')
    for (const query of ['?after=', '?after=-1', '?after=x']) await s.call(400, ana, `GET /v1/stream${query}`)
  })

  test('the first event says where to resume from', async () => {
    const s = setup()
    const ana = await s.join(ANA, 'ana')
    for (let i = 0; i < 3; i++) await s.post(ana, 'general', String(i))
    // Without after: from now on.
    const fresh = await s.openStream(ana, null)
    expect(await fresh.nextEvent('channels')).toMatchObject({ id: '3' })
    // With after: not further than what has been sent, or a drop right here would lose messages.
    const resumed = await s.openStream(ana, 1)
    expect(await resumed.nextEvent('channels')).toMatchObject({ id: '1' })
    expect(await resumed.next()).toMatchObject({ id: 2 })
    await s.post(ana, 'general', 'new')
    expect(await fresh.next()).toMatchObject({ id: 4 })
  })

  test('heartbeats keep the stream open, and closing it leaves nothing behind', async () => {
    const s = setup({ heartbeatMs: 50 })
    const ana = await s.join(ANA, 'ana')
    const stream = await s.openStream(ana)
    await Bun.sleep(1500) // longer than idleTimeout, which is 1 s here
    expect(stream.raw()).toContain(': heartbeat')
    await s.post(ana, 'general', 'still here')
    expect(await stream.next()).toMatchObject({ text: 'still here' })
    expect(s.hub.size).toBe(1)
    stream.close()
    for (let i = 0; i < 100 && s.hub.size > 0; i++) await Bun.sleep(20)
    expect(s.hub.size).toBe(0)
  })

  // With a long heartbeat, so that it cannot hide a stream that was left behind.
  const expectNoStreams = async (s: ReturnType<typeof setup>) => {
    for (let i = 0; i < 25 && s.hub.size > 0; i++) await Bun.sleep(20)
    expect(s.hub.size).toBe(0)
  }

  test('a stream ends as soon as the client goes away', async () => {
    const s = setup({ heartbeatMs: 10_000 })
    const ana = await s.join(ANA, 'ana')
    const idle = await s.openStream(ana)
    expect(s.hub.size).toBe(1)
    idle.close()
    await expectNoStreams(s)

    // Also in the middle of a batch that the client is too slow to read.
    for (let i = 0; i < 150; i++) await s.post(ana, 'general', '🙂'.repeat(4000))
    const socket = await Bun.connect({ hostname: '127.0.0.1', port: Number(new URL(s.url).port), socket: { data: (socket) => void socket.pause() } })
    socket.write(`GET /v1/stream?after=0 HTTP/1.1\r\nHost: x\r\nAuthorization: Bearer ${ana}\r\n\r\n`)
    await Bun.sleep(100)
    expect(s.hub.size).toBe(1)
    socket.terminate()
    await expectNoStreams(s)
  })

  test('also if it goes away while the list of channels is being sent', async () => {
    const s = setup({ heartbeatMs: 10_000 })
    const ana = await s.join(ANA, 'ana')
    // A list too long for the buffers of the connection.
    s.store.db.run(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 60000)
      INSERT INTO channels (name) SELECT printf('channel-%022d', i) FROM n`)
    s.store.db.run('INSERT OR IGNORE INTO channel_members (channel_id, user_id) SELECT c.id, u.id FROM channels c, users u')
    // How many lists fit in the connection before the next one has to wait depends
    // on Bun: with one of these, the client leaves while the last one is waiting.
    for (let lists = 1; lists <= 4; lists++) {
      const socket = await Bun.connect({ hostname: '127.0.0.1', port: Number(new URL(s.url).port), socket: { data: (socket) => void socket.pause() } })
      socket.write(`GET /v1/stream HTTP/1.1\r\nHost: x\r\nAuthorization: Bearer ${ana}\r\n\r\n`)
      for (let i = 1; i < lists; i++) {
        await Bun.sleep(100)
        await s.call(201, ana, 'POST /v1/channels', { name: `more-${lists}-${i}`, private: false })
      }
      await Bun.sleep(100)
      expect(s.hub.size).toBe(1)
      socket.terminate()
      await expectNoStreams(s)
    }
  })

  test('HEAD does not open a stream', async () => {
    const s = setup({ heartbeatMs: 10_000 })
    const ana = await s.join(ANA, 'ana')
    expect((await s.request(ana, 'HEAD /v1/stream?after=0')).status).toBe(405)
    expect(s.hub.size).toBe(0)
  })

  test('closing a session cuts its streams right away', async () => {
    const s = setup()
    const ana = await s.join(ANA, 'ana')
    const other = await s.login(ANA)
    const streams = [await s.openStream(other), await s.openStream(other)]
    const sessions: Session[] = await s.call(200, ana, 'GET /v1/sessions')
    await s.call(204, ana, `DELETE /v1/sessions/${sessions.find((x) => !x.current)!.id}`)
    for (const stream of streams) expect(await stream.next()).toBeNull()
    await s.call(401, other, 'GET /v1/me')

    const mine = await s.openStream(ana)
    await s.call(204, ana, 'POST /v1/auth/logout')
    expect(await mine.next()).toBeNull()
    await s.call(401, ana, 'GET /v1/me')
  })
})

test('nothing secret ends up in the logs or the database', async () => {
  const s = setup()
  const text = 'very-private-text'
  const code = await s.askCode(ANA)
  const { token } = await s.verify(200, ANA, code)
  await s.call(200, token, 'PUT /v1/me/alias', { alias: 'ana' })
  const stream = await s.openStream(token)
  await s.post(token, 'general', text)
  expect(JSON.stringify(await stream.next())).not.toContain('@')
  // A private conversation leaves no trace, not even encrypted or of who talks to whom.
  const luis = await s.join(LUIS, 'luis')
  const hidden = { conversation: 'conversation-id-123456', payload: 'private-payload' }
  await s.call(202, luis, 'POST /v1/private/ana', { ...hidden, kind: 'message' })
  expect(await stream.private()).toMatchObject(hidden)
  // Errors are logged without content too: broken JSON and a SQLite failure.
  await fetch(`${s.url}/v1/channels/general/messages`, { method: 'POST', headers: { Authorization: `Bearer ${token}` }, body: text })
  const db = ['', '-wal'].map((suffix) => readFileSync(s.db + suffix, 'latin1')).join('')
  s.store.db.run('ALTER TABLE messages RENAME TO broken')
  await s.call(500, token, 'POST /v1/channels/general/messages', { text })

  const logs = s.logs.join('\n')
  expect(logs).toContain('internal error')
  expect(logs).toContain('POST /v1/auth/session 200')
  expect(logs).toContain('POST /v1/channels/:channel/messages 201')
  expect(logs).toContain('POST /v1/private/:alias 202')
  for (const secret of [code, token, text, ANA, ...Object.values(hidden)]) expect(logs).not.toContain(secret)
  expect(s.console.join('\n')).not.toContain(hidden.payload)

  expect(db).toContain(text) // otherwise the check below would prove nothing
  for (const secret of [code, token, ...Object.values(hidden)]) expect(db).not.toContain(secret)
  expect(statSync(s.db).mode & 0o777).toBe(0o600)
})

describe('login codes by email', () => {
  /** Stands in for Resend. */
  function fakeResend(answer: () => Response) {
    const requests: { authorization: string | null; body: any }[] = []
    const server = Bun.serve({
      port: 0,
      hostname: '127.0.0.1',
      async fetch(request) {
        requests.push({ authorization: request.headers.get('Authorization'), body: await request.json() })
        return answer()
      },
    })
    cleanups.push(() => server.stop(true))
    return { requests, sendCode: resendSender('re_test', 'httchat <login@example.com>', server.url.href) }
  }
  const until = async (done: () => boolean) => {
    for (let i = 0; i < 100 && !done(); i++) await Bun.sleep(10)
    expect(done()).toBe(true)
  }

  test('the code arrives only by email, and only if the address is allowed', async () => {
    const { requests, sendCode } = fakeResend(() => Response.json({ id: 'x' }))
    const s = setup({ sendCode })
    const denied = await s.request('', 'POST /v1/auth/code', { email: STRANGER })
    expect(await s.request('', 'POST /v1/auth/code', { email: ANA })).toEqual(denied)
    await until(() => requests.length > 0)
    await Bun.sleep(50)
    expect(requests).toHaveLength(1)
    const { authorization, body } = requests[0]!
    expect(authorization).toBe('Bearer re_test')
    expect(body).toMatchObject({ from: 'httchat <login@example.com>', to: [ANA] })
    const code = /\d{6}/.exec(body.text)![0]
    expect(body.subject).toContain(code)
    await s.verify(200, ANA, code)
    expect(s.console).toEqual([])
    expect(s.logs.join()).not.toMatch(new RegExp(`${code}|@`))
  })

  test('the answer does not wait for the email, and a failure is logged without private data', async () => {
    let release = () => {}
    const wait = new Promise<void>((resolve) => (release = resolve))
    const sent: string[] = []
    const { requests, sendCode } = fakeResend(() =>
      Response.json({ name: 'validation_error', message: `You can only send to your own address (${ANA}).` }, { status: 403 }),
    )
    const s = setup({
      sendCode: async (email, code) => {
        sent.push(code)
        await wait
        return sendCode(email, code)
      },
    })
    await s.call(202, '', 'POST /v1/auth/code', { email: ANA })
    release()
    await until(() => s.logs.some((line) => line.includes('could not send')))
    expect(requests).toHaveLength(1)
    const logs = s.logs.join('\n')
    expect(logs).toContain('could not send a login code: Resend answered 403: You can only send to your own address ([email]).')
    for (const secret of [ANA, sent[0]!, 're_test']) expect(logs).not.toContain(secret)
  })
})

test('invalid emails', () => {
  for (const bad of ['', 'ana', 'ana@', 'ana@local', 'Ana <ana@example.com>', 'ana@example.com\r\nBcc: x@y.z', 'Karl@example.com', `${'a'.repeat(250)}@b.com`, 7, null]) {
    expect(normalizeEmail(bad)).toBeNull()
  }
  expect(normalizeEmail(' Ana.Gil+chat@Example.com ')).toBe('ana.gil+chat@example.com')
})

test('IPv6 addresses are grouped by /64', () => {
  expect(ipKey('192.0.2.1')).toBe('192.0.2.1')
  expect(ipKey('::ffff:192.0.2.1')).toBe('192.0.2.1')
  expect(ipKey('2001:db8:1:2:aaaa::1')).toBe('2001:db8:1:2::/64')
  expect(ipKey('2001:0db8:1:2:bbbb:0:0:9')).toBe('2001:db8:1:2::/64')
  expect(ipKey('::1')).toBe('0:0:0:0::/64')
})

test('the address of the client', () => {
  const proxies = ['192.0.2.1']
  expect(clientIp('192.0.2.1', '203.0.113.9, 198.51.100.1', proxies)).toBe('198.51.100.1')
  expect(clientIp('::ffff:192.0.2.1', '2001:db8::1', proxies)).toBe('2001:db8::1')
  for (const nothing of [null, '', 'x, ']) expect(clientIp('192.0.2.1', nothing, proxies)).toBe('192.0.2.1')
  expect(clientIp('192.0.2.2', '198.51.100.1', proxies)).toBe('192.0.2.2')
  expect(clientIp('192.0.2.1', '198.51.100.1', [])).toBe('192.0.2.1')
})

test('anyone can ask whether this is an httchat server, and which version', async () => {
  expect(await setup().call(200, '', 'GET /v1/server')).toEqual({ name: 'httchat', api: API_VERSION, version: 'dev' })
})

test('the health check needs no session and fills no logs', async () => {
  const s = setup()
  expect(await s.call(200, '', 'GET /v1/health')).toEqual({})
  expect(s.logs).toEqual([])
  s.store.db.run('ALTER TABLE messages RENAME TO broken')
  await s.call(500, '', 'GET /v1/health')
})

test('configuration', () => {
  const dir = mkdtempSync(join(tmpdir(), 'httchat-'))
  cleanups.push(() => rmSync(dir, { recursive: true }))
  const path = join(dir, 'c.json')
  const load = (config: unknown) => {
    writeFileSync(path, typeof config === 'string' ? config : JSON.stringify(config))
    return () => loadConfig(path)
  }
  expect(load({ admin_email: 'A@b.com', dev: true })()).toMatchObject({ admin_email: 'a@b.com', port: 4488, host: '127.0.0.1' })
  for (const email_from of [undefined, '', 'httchat', 'httchat <login>', 'a <b@c.com>\r\nBcc: <x@y.com>', 7]) {
    expect(load({ admin_email: 'a@b.com', email_from })).toThrow('email_from')
  }
  expect(load({ admin_email: 'a@b.com', dev: 'no' })).toThrow('dev')
  for (const email_from of ['login@b.com', 'httchat <login@b.com>']) {
    expect(load({ admin_email: 'a@b.com', email_from })()).toMatchObject({ dev: false, email_from })
  }
  for (const trusted_proxies of ['192.0.2.1', ['proxy'], [7], ['192.0.2.0/24']]) {
    expect(load({ admin_email: 'a@b.com', dev: true, trusted_proxies })).toThrow('trusted_proxies')
  }
  expect(load({ admin_email: 'a@b.com', dev: true, trusted_proxies: ['192.0.2.1', '::1'] })().trusted_proxies).toHaveLength(2)
  expect(load({ dev: true })).toThrow('admin_email')
  expect(load({ admin_email: 'a@b.com', dev: true, admin_emial: 'a@b.com' })).toThrow('admin_emial')
  expect(load('{')).toThrow('cannot read')
})
