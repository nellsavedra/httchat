import { randomBytes, timingSafeEqual } from 'node:crypto'
import { Hono, type Context } from 'hono'
import { matchedRoutes } from 'hono/route'
import {
  API_VERSION,
  ApiError,
  MAX_MESSAGE_LENGTH,
  MAX_PRIVATE_PAYLOAD,
  PRIVATE_KINDS,
  SERVER_VERSION,
  type Channel,
  type Member,
  type ServerInfo,
  type User,
} from './api.ts'
import {
  CODE_MAX_ATTEMPTS,
  CODE_TTL,
  CODES_PER_EMAIL,
  CODES_PER_IP,
  hashCode,
  hashToken,
  ipKey,
  LIMIT_WINDOW,
  Limiter,
  newCode,
  newToken,
  PRIVATE_PER_USER,
  PRIVATE_WINDOW,
  VERIFICATIONS_PER_IP,
} from './auth.ts'
import { normalizeEmail, type Config } from './config.ts'
import type { SendCode } from './email.ts'
import { type Identity, type Store } from './store.ts'
import { Hub, streamMessages } from './stream.ts'

export type AppOptions = {
  config: Config
  store: Store
  hub: Hub
  /** Receives a log line. It never carries message text, codes, tokens or emails. */
  log: (line: string) => void
  /** Login codes go here in development mode, separate from the logs. */
  console: (line: string) => void
  /** Sends the login codes when it is not in development mode. */
  sendCode: SendCode
  now: () => number
  heartbeatMs: number
}

type Env = {
  /** Address of the client; see clientIp. */
  Bindings: { ip: string }
  Variables: { me: Identity; tokenHash: Uint8Array }
}

const DEFAULT_HISTORY = 50
const MAX_HISTORY = 200
const MAX_DEVICE_LENGTH = 64

/** ASCII only, so nobody can imitate someone else's alias with lookalike letters. */
const aliasPattern = /^[A-Za-z0-9_-]{2,20}$/
const channelPattern = /^[a-z0-9_-]{2,30}$/

/** 16 random bytes in base64url. */
const conversationPattern = /^[A-Za-z0-9_-]{22}$/
const payloadPattern = /^[A-Za-z0-9_-]*$/

export function createApp({ config, store, hub, log, console, sendCode, now, heartbeatMs }: AppOptions) {
  // Changes on every start and is never stored: restarting invalidates pending
  // codes, which only last 10 minutes anyway.
  const codeSecret = randomBytes(32)
  const codesByEmail = new Limiter(CODES_PER_EMAIL, LIMIT_WINDOW)
  const codesByIp = new Limiter(CODES_PER_IP, LIMIT_WINDOW)
  const verificationsByIp = new Limiter(VERIFICATIONS_PER_IP, LIMIT_WINDOW)
  const privateByUser = new Limiter(PRIVATE_PER_USER, PRIVATE_WINDOW)

  const app = new Hono<Env>()

  // For whoever watches that the server is up. Before the logs, which it would fill.
  app.get('/v1/health', (c) => {
    store.lastMessageId() // the database answers
    return c.json({})
  })

  // Logs the route pattern, without parameters or body.
  app.use(async (c, next) => {
    const start = performance.now()
    await next()
    const route = matchedRoutes(c).findLast(({ path }) => path !== '/*')?.path ?? '(no route)'
    log(`${c.req.method} ${route} ${c.res.status} ${Math.round(performance.now() - start)} ms`)
  })

  const logError = (error: unknown) => log(`internal error: ${error instanceof Error ? error.stack : String(error)}`)

  app.onError((error, c) => {
    if (error instanceof ApiError) return c.json({ error: error.code, message: error.message }, error.status)
    logError(error)
    return c.json({ error: 'internal', message: 'internal server error' }, 500)
  })
  app.notFound((c) => c.json({ error: 'not_found', message: 'no such route' }, 404))

  // --- No session needed ---

  // Clients ask before anything else, to know whether they can talk to this server.
  app.get('/v1/server', (c) =>
    c.json({ name: 'httchat', api: API_VERSION, version: SERVER_VERSION } satisfies ServerInfo),
  )

  const hasAccess = (email: string) => email === config.admin_email || store.isAccepted(email)

  function newLoginCode(email: string): string {
    const code = newCode()
    store.saveCode(email, hashCode(codeSecret, email, code), now(), now() + CODE_TTL)
    return code
  }

  function deliver(email: string, code: string) {
    if (config.dev) console(`[dev] code for ${email}: ${code} (expires in ${CODE_TTL / 60_000} min)`)
    else sendCode(email, code).catch((error) => log(`could not send a login code: ${error.message}`))
  }

  // Always gives the same answer and does the same work, whether or not the
  // account exists: otherwise anyone could find out who has one.
  app.post('/v1/auth/code', async (c) => {
    const email = normalizeEmail((await readBody(c)).email)
    if (!email) throw new ApiError(400, 'bad_request', 'that email is not valid')
    if (!codesByIp.allow(ipKey(c.env.ip), now()) || !codesByEmail.allow(email, now())) {
      throw new ApiError(429, 'rate_limited', 'too many codes requested; try again later')
    }
    const code = newLoginCode(email)
    // After answering: otherwise the time it takes would reveal which emails have an account.
    setImmediate(() => {
      try {
        if (hasAccess(email)) deliver(email, code)
        else if (store.requestAdmission(email, now())) hub.wake() // tells the admin
      } catch (error) {
        logError(error)
      }
    })
    return c.json({}, 202)
  })

  app.post('/v1/auth/session', async (c) => {
    const body = await readBody(c)
    if (!verificationsByIp.allow(ipKey(c.env.ip), now())) {
      throw new ApiError(429, 'rate_limited', 'too many attempts; try again later')
    }
    const token = newToken()
    const user = login(normalizeEmail(body.email), text(body.code).trim(), token, deviceName(body.device))
    if (!user) throw new ApiError(401, 'invalid_code', 'wrong or expired code')
    return c.json({ token, user })
  })

  /** Returns null, without saying why, if anything does not match. */
  function login(email: string | null, code: string, token: string, device: string): User | null {
    if (!email) return null
    const expected = store.takeAttempt(email, CODE_MAX_ATTEMPTS, now())
    if (!expected || !timingSafeEqual(expected, hashCode(codeSecret, email, code))) return null
    if (!hasAccess(email)) return null
    return store.login(email, email === config.admin_email, hashToken(token), device, now())
  }

  // --- Session: everything registered from here on requires one ---

  app.use(async (c, next) => {
    const token = /^Bearer (.+)$/.exec(c.req.header('Authorization') ?? '')?.[1]
    if (!token) throw new ApiError(401, 'unauthorized', 'log in first')
    const tokenHash = hashToken(token)
    const me = store.authenticate(tokenHash, now())
    if (!me) throw new ApiError(401, 'unauthorized', 'the session is not valid or has been closed')
    c.set('me', me)
    c.set('tokenHash', tokenHash)
    await next()
  })

  app.get('/v1/me', (c) => {
    const { alias, admin } = c.var.me
    return c.json({ alias, admin } satisfies User)
  })

  app.put('/v1/me/alias', async (c) => {
    const alias = text((await readBody(c)).alias)
    if (!aliasPattern.test(alias)) {
      throw new ApiError(400, 'bad_request', 'an alias has 2 to 20 unaccented letters, digits, _ or -')
    }
    const result = store.setAlias(c.var.me.userId, alias)
    if (result === 'taken') throw new ApiError(409, 'alias_taken', 'that alias is taken')
    if (result === 'already_set') throw new ApiError(409, 'alias_already_set', 'you already have an alias and it cannot be changed')
    return c.json({ alias, admin: c.var.me.admin } satisfies User)
  })

  app.get('/v1/sessions', (c) => c.json(store.sessions(c.var.me.userId, c.var.me.sessionId)))

  app.delete('/v1/sessions/:id', (c) => endSession(c, Number(c.req.param('id'))))

  /** Lets someone in, whether or not they have asked, or takes away their access. They can be named by alias too. */
  app.post('/v1/admissions', async (c) => {
    if (!c.var.me.admin) throw new ApiError(403, 'not_admin', 'only the admin can do that')
    const body = await readBody(c)
    const user = body.alias === undefined ? null : store.findUser(text(body.alias))
    if (body.alias !== undefined && !user) throw new ApiError(404, 'not_found', 'nobody has that alias')
    const email = user?.email ?? normalizeEmail(body.email)
    if (!email) throw new ApiError(400, 'bad_request', 'that email is not valid')
    if (typeof body.accept !== 'boolean') throw new ApiError(400, 'bad_request', 'accept must be true or false')
    if (email === config.admin_email) throw new ApiError(400, 'bad_request', 'the admin always has access')
    const waiting = store.decideAdmission(email, body.accept, now())
    // Whoever was waiting is still looking at the screen that asks for the code.
    if (waiting && body.accept) deliver(email, newLoginCode(email))
    hub.wake() // cuts the streams of whoever lost access
    return c.body(null, 204)
  })

  app.post('/v1/auth/logout', (c) => endSession(c, c.var.me.sessionId))

  function endSession(c: Context<Env>, sessionId: number) {
    if (!Number.isSafeInteger(sessionId) || !store.closeSession(c.var.me.userId, sessionId)) {
      throw new ApiError(404, 'not_found', 'you have no session with that number')
    }
    hub.wake() // cuts its stream now instead of at the next heartbeat
    return c.body(null, 204)
  }

  // --- Alias: everything registered from here on requires one ---

  app.use(async (c, next) => {
    if (!c.var.me.alias) throw new ApiError(403, 'alias_required', 'pick an alias first')
    await next()
  })

  app.get('/v1/channels', (c) => c.json(store.visibleChannels(c.var.me.userId) satisfies Channel[]))

  app.post('/v1/channels', async (c) => {
    const body = await readBody(c)
    const name = text(body.name)
    if (!channelPattern.test(name)) {
      throw new ApiError(400, 'bad_request', 'a channel name has 2 to 30 unaccented lowercase letters, digits, _ or -')
    }
    if (typeof body.private !== 'boolean') throw new ApiError(400, 'bad_request', 'private must be true or false')
    // This does reveal that the name is in use, even by a private channel.
    if (!store.createChannel(c.var.me.userId, name, body.private)) {
      throw new ApiError(409, 'channel_taken', 'that channel name is taken')
    }
    hub.wake()
    return c.body(null, 201)
  })

  app.post('/v1/channels/:channel/join', (c) => {
    const result = store.joinChannel(c.var.me.userId, c.req.param('channel'))
    if (result === 'not_found') throw channelNotFound()
    if (result === 'banned') throw new ApiError(403, 'banned', 'you are banned from that channel')
    hub.wake()
    return c.body(null, 204)
  })

  app.post('/v1/channels/:channel/leave', (c) => {
    const result = store.leaveChannel(c.var.me.userId, c.req.param('channel'))
    if (result === 'not_member') throw channelNotFound()
    if (result === 'owner') throw new ApiError(409, 'owner_cannot_leave', 'the owner of a channel cannot leave it')
    hub.wake()
    return c.body(null, 204)
  })

  app.get('/v1/channels/:channel/members', (c) => {
    const members = store.members(c.var.me.userId, c.req.param('channel'))
    if (!members) throw channelNotFound()
    return c.json(members.map(({ userId, alias, owner }) => ({ alias, owner, online: hub.online(userId) })) satisfies Member[])
  })

  app.put('/v1/channels/:channel/members/:alias', (c) => changeMember(c, c.req.param('channel'), c.req.param('alias'), 'add'))

  app.delete('/v1/channels/:channel/members/:alias', (c) => changeMember(c, c.req.param('channel'), c.req.param('alias'), 'remove'))

  app.put('/v1/channels/:channel/bans/:alias', (c) => changeMember(c, c.req.param('channel'), c.req.param('alias'), 'ban'))

  app.delete('/v1/channels/:channel/bans/:alias', (c) => changeMember(c, c.req.param('channel'), c.req.param('alias'), 'unban'))

  function changeMember(c: Context<Env>, channel: string, alias: string, change: 'add' | 'remove' | 'ban' | 'unban') {
    const result = store.changeMember(c.var.me.userId, channel, alias, change)
    if (result === 'not_member') throw channelNotFound()
    if (result === 'not_allowed') throw notAllowed(change === 'add' ? 'only the owner of the channel can do that' : undefined)
    if (result === 'owner') throw new ApiError(409, 'owner_cannot_leave', 'the owner of a channel cannot be removed from it')
    if (result === 'admin') throw new ApiError(400, 'bad_request', 'the admin cannot be banned')
    if (result === 'no_user') {
      throw new ApiError(404, 'not_found', change === 'remove' ? 'nobody in the channel has that alias' : 'nobody has that alias')
    }
    hub.wake() // a removed member stops receiving messages now
    return c.body(null, 204)
  }

  app.get('/v1/channels/:channel/messages', (c) => {
    const limit = Number(c.req.query('limit') ?? DEFAULT_HISTORY)
    if (!Number.isInteger(limit) || limit < 1 || limit > MAX_HISTORY) {
      throw new ApiError(400, 'bad_request', `limit goes from 1 to ${MAX_HISTORY}`)
    }
    const messages = store.history(c.var.me.userId, c.req.param('channel'), limit)
    if (!messages) throw channelNotFound()
    return c.json(messages)
  })

  app.post('/v1/channels/:channel/messages', async (c) => {
    // toWellFormed replaces lone surrogates, which cannot be stored as UTF-8.
    const message = text((await readBody(c)).text).toWellFormed()
    if (!message.trim()) throw new ApiError(400, 'bad_request', 'the message is empty')
    if ([...message].length > MAX_MESSAGE_LENGTH) {
      throw new ApiError(400, 'bad_request', `the message is longer than ${MAX_MESSAGE_LENGTH} characters`)
    }
    const id = store.addMessage(c.var.me.userId, c.req.param('channel'), message, now())
    if (id === null) throw channelNotFound()
    hub.wake()
    return c.json({ id }, 201)
  })

  app.delete('/v1/channels/:channel/messages/:id', (c) => {
    const result = store.deleteMessage(c.var.me.userId, c.req.param('channel'), messageId(c.req.param('id')), now())
    if (result === 'not_member') throw channelNotFound()
    if (result === 'not_found') throw new ApiError(404, 'not_found', 'that message does not exist')
    if (result === 'not_allowed') throw notAllowed()
    hub.wake()
    return c.body(null, 204)
  })

  app.post('/v1/channels/:channel/read', async (c) => {
    const id = messageId((await readBody(c)).id)
    if (!store.markRead(c.var.me.userId, c.req.param('channel'), id)) throw channelNotFound()
    hub.wake(c.var.me.userId) // their other devices
    return c.body(null, 204)
  })

  app.get('/v1/stream', (c) => {
    // Hono also sends HEAD here and then drops the body, so the stream would
    // never find out that nobody is reading it.
    if (c.req.method !== 'GET') return c.body(null, 405)
    const query = c.req.query('after')
    const after = query === undefined ? null : Number(query || NaN)
    if (after !== null && (!Number.isSafeInteger(after) || after < 0)) {
      throw new ApiError(400, 'bad_request', 'after must be the id of the last event received')
    }
    const { me, tokenHash } = c.var
    return streamMessages(c, { store, hub, userId: me.userId, tokenHash, after, heartbeatMs, now, onError: logError })
  })

  /**
   * Relays one step of a private conversation to every open client of the other
   * person. Nothing is stored or logged, and the server does not remember which
   * conversations exist: the clients check each step.
   */
  app.post('/v1/private/:alias', async (c) => {
    const body = await readBody(c)
    const conversation = text(body.conversation)
    const payload = text(body.payload)
    const kind = PRIVATE_KINDS.find((kind) => kind === body.kind)
    if (!kind || !conversationPattern.test(conversation) || !payloadPattern.test(payload) || payload.length > MAX_PRIVATE_PAYLOAD) {
      throw new ApiError(400, 'bad_request', 'that is not a valid private event')
    }
    const { userId, alias } = c.var.me
    if (!privateByUser.allow(String(userId), now())) throw new ApiError(429, 'rate_limited', 'too many private messages; wait a minute')
    const other = store.findUser(c.req.param('alias'))
    if (!other) throw new ApiError(404, 'not_found', 'nobody has that alias')
    if (other.userId === userId) throw new ApiError(400, 'bad_request', 'you cannot open a private conversation with yourself')
    if (!hub.send(other.userId, { from: alias, conversation, kind, payload })) {
      throw new ApiError(409, 'offline', 'that person is not connected')
    }
    return c.body(null, 202)
  })

  return app
}

/** Same error for a missing channel and for a non-member, so it does not reveal which private channels exist. */
const channelNotFound = () => new ApiError(404, 'not_found', 'that channel does not exist or you are not a member')

const notAllowed = (message = 'only the owner of the channel and the admin can do that') => new ApiError(403, 'not_owner', message)

function messageId(value: unknown): number {
  const id = Number(value)
  if (!Number.isSafeInteger(id) || id < 1) throw new ApiError(400, 'bad_request', 'that is not the id of a message')
  return id
}

const text = (value: unknown) => (typeof value === 'string' ? value : '')

const deviceName = (value: unknown) => [...text(value).toWellFormed().trim()].slice(0, MAX_DEVICE_LENGTH).join('') || 'unnamed'

async function readBody(c: Context): Promise<Record<string, unknown>> {
  const body: unknown = await c.req.json().catch(() => null)
  if (typeof body !== 'object' || body === null) throw new ApiError(400, 'bad_request', 'the request is not valid JSON')
  return body as Record<string, unknown>
}
