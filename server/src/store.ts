import { Database } from 'bun:sqlite'
import { closeSync, openSync } from 'node:fs'
import { GENERAL_CHANNEL, type AdmissionRequest, type Channel, type Message, type Session, type User } from './api.ts'

/**
 * Applied in order; PRAGMA user_version holds how many have run. There is no
 * table for private conversations, on purpose.
 */
const migrations = [
  `
  CREATE TABLE users (
    id       INTEGER PRIMARY KEY,
    email    TEXT NOT NULL UNIQUE,
    alias    TEXT UNIQUE COLLATE NOCASE,
    is_admin INTEGER NOT NULL DEFAULT 0,
    blocked  INTEGER NOT NULL DEFAULT 0,
    created  INTEGER NOT NULL
  );
  CREATE TABLE otp_codes (
    email    TEXT PRIMARY KEY,
    hash     BLOB NOT NULL,
    expires  INTEGER NOT NULL,
    attempts INTEGER NOT NULL DEFAULT 0,
    used     INTEGER NOT NULL DEFAULT 0
  );
  CREATE TABLE sessions (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    user_id    INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    token_hash BLOB NOT NULL UNIQUE,
    device     TEXT NOT NULL,
    created    INTEGER NOT NULL,
    last_used  INTEGER NOT NULL
  );
  CREATE INDEX sessions_user ON sessions(user_id);
  CREATE TABLE channels (
    id         INTEGER PRIMARY KEY,
    name       TEXT NOT NULL UNIQUE COLLATE NOCASE,
    is_private INTEGER NOT NULL DEFAULT 0,
    owner_id   INTEGER REFERENCES users(id)
  );
  CREATE TABLE channel_members (
    channel_id INTEGER NOT NULL REFERENCES channels(id) ON DELETE CASCADE,
    user_id    INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    last_read  INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (channel_id, user_id)
  ) WITHOUT ROWID;
  CREATE INDEX channel_members_user ON channel_members(user_id);
  CREATE TABLE messages (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    channel_id INTEGER NOT NULL REFERENCES channels(id) ON DELETE CASCADE,
    user_id    INTEGER NOT NULL REFERENCES users(id),
    text       TEXT NOT NULL,
    created    INTEGER NOT NULL
  );
  CREATE INDEX messages_channel ON messages(channel_id, id);
  INSERT INTO channels (name) VALUES ('${GENERAL_CHANNEL}');
  `,
  `
  CREATE TABLE admissions (
    email   TEXT PRIMARY KEY,
    status  TEXT NOT NULL CHECK (status IN ('pending', 'accepted', 'declined')),
    created INTEGER NOT NULL
  );
  INSERT INTO admissions (email, status, created) SELECT email, 'accepted', created FROM users;
  `,
  // Blocking someone is now declining their admission, so there is a single place
  // that says who has access. As always when declining, it closes their sessions.
  `
  INSERT INTO admissions (email, status, created) SELECT email, 'declined', created FROM users WHERE blocked = 1
    ON CONFLICT (email) DO UPDATE SET status = 'declined';
  DELETE FROM sessions WHERE user_id IN (SELECT id FROM users WHERE blocked = 1);
  ALTER TABLE users DROP COLUMN blocked;
  ALTER TABLE messages ADD COLUMN deletes INTEGER;
  CREATE TABLE channel_bans (
    channel_id INTEGER NOT NULL REFERENCES channels(id) ON DELETE CASCADE,
    user_id    INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    PRIMARY KEY (channel_id, user_id)
  ) WITHOUT ROWID;
  UPDATE channel_members SET last_read = (SELECT coalesce(max(id), 0) FROM messages);
  `,
]

/** Requests to join that can wait at once, so that nobody can flood the admin. */
export const MAX_PENDING = 50

/** How long a write waits while another process has the database locked. */
const BUSY_TIMEOUT = 5000

/** Between tries to empty the write-ahead log. */
const EMPTY_LOG_RETRY = 1000

/** Who is making the request, and from which session. */
export type Identity = User & { userId: number; sessionId: number }

type MessageRow = Omit<Message, 'created' | 'deletes'> & { created: number; deletes: number | null }

type ChannelRow = { name: string; private: number; owner: string | null; member: number; last_read: number | null }

/** A channel, for one of its members. Moderating it is for its owner and for the admin. */
type Membership = { id: number; ownerId: number | null; owner: boolean; moderator: boolean }

type Refusal = 'not_member' | 'not_allowed'

const iso = (ms: number) => new Date(ms).toISOString()
const toMessage = ({ deletes, ...row }: MessageRow): Message => ({ ...row, created: iso(row.created), ...(deletes && { deletes }) })
const toChannel = (row: ChannelRow): Channel => ({
  name: row.name,
  private: row.private === 1,
  owner: row.owner ?? '',
  member: row.member === 1,
  last_read: row.last_read ?? 0,
})

/** Add a condition on `cm` (the user's own membership) or `c`: private channels must never show up for non-members. */
const selectChannels = `
  SELECT c.name, c.is_private AS private, o.alias AS owner, cm.user_id IS NOT NULL AS member, cm.last_read
  FROM channels c
  LEFT JOIN channel_members cm ON cm.channel_id = c.id AND cm.user_id = $userId
  LEFT JOIN users o ON o.id = c.owner_id`

/** Channel membership is part of the query: without it, no row comes out. */
const selectMessages = `
  SELECT m.id, c.name AS channel, u.alias, m.text, m.created, m.deletes
  FROM messages m
  JOIN channels c ON c.id = m.channel_id
  JOIN channel_members cm ON cm.channel_id = m.channel_id
  JOIN users u ON u.id = m.user_id
  WHERE cm.user_id = $userId`

/**
 * The whole database. bun:sqlite is synchronous, so no other request can slip
 * in halfway through a method.
 */
export class Store {
  readonly db: Database
  #emptyLogTimer: Timer | undefined

  constructor(path: string) {
    // Created before SQLite does it, so that only its owner can read it.
    closeSync(openSync(path, 'a', 0o600))
    this.db = new Database(path, { strict: true })
    this.db.run('PRAGMA journal_mode = WAL')
    this.db.run(`PRAGMA busy_timeout = ${BUSY_TIMEOUT}`)
    this.db.run('PRAGMA foreign_keys = ON')
    // Deleted messages are overwritten, instead of staying in the file until the space is reused.
    this.db.run('PRAGMA secure_delete = ON')
    this.#migrate()
  }

  #migrate() {
    const { user_version } = this.db.query<{ user_version: number }, []>('PRAGMA user_version').get()!
    if (user_version > migrations.length) {
      throw new Error(`the database is from a newer version (${user_version}) than this server`)
    }
    for (let version = user_version; version < migrations.length; version++) {
      this.db.transaction(() => {
        this.db.run(migrations[version]!)
        this.db.run(`PRAGMA user_version = ${version + 1}`)
      })()
    }
  }

  close() {
    clearTimeout(this.#emptyLogTimer)
    this.db.close()
  }

  /** Leaves the account in the configuration as the only admin. */
  syncAdmin(email: string) {
    this.db.query('UPDATE users SET is_admin = (email = $email)').run({ email })
  }

  /**
   * Notes that someone without access wants it. Returns false if there is nothing
   * new to tell the admin: they already know, they declined it, or there are too
   * many waiting.
   */
  requestAdmission(email: string, now: number): boolean {
    return (
      this.db
        .query(
          `INSERT INTO admissions (email, status, created)
           SELECT $email, 'pending', $now
           WHERE (SELECT count(*) FROM admissions WHERE status = 'pending') < $max
           ON CONFLICT (email) DO NOTHING RETURNING email`,
        )
        .get({ email, now, max: MAX_PENDING }) !== null
    )
  }

  pendingAdmissions(): AdmissionRequest[] {
    return this.db
      .query<{ email: string; created: number }, []>(`SELECT email, created FROM admissions WHERE status = 'pending' ORDER BY created, email`)
      .all()
      .map(({ email, created }) => ({ email, requested: iso(created) }))
  }

  isAccepted(email: string): boolean {
    return this.db.query(`SELECT 1 FROM admissions WHERE email = $email AND status = 'accepted'`).get({ email }) !== null
  }

  /** Gives or takes away access, which also closes their sessions. Returns whether they were waiting for it. */
  decideAdmission(email: string, accept: boolean, now: number): boolean {
    return this.db.transaction(() => {
      const waiting = this.db.query(`SELECT 1 FROM admissions WHERE email = $email AND status = 'pending'`).get({ email }) !== null
      this.db
        .query(
          `INSERT INTO admissions (email, status, created) VALUES ($email, $status, $now)
           ON CONFLICT (email) DO UPDATE SET status = excluded.status`,
        )
        .run({ email, status: accept ? 'accepted' : 'declined', now })
      if (!accept) this.db.query('DELETE FROM sessions WHERE user_id = (SELECT id FROM users WHERE email = $email)').run({ email })
      return waiting
    })()
  }

  /** Saves the code for an email, replacing the previous one if there was any. */
  saveCode(email: string, hash: Uint8Array, now: number, expires: number) {
    this.db.query('DELETE FROM otp_codes WHERE expires <= $now').run({ now })
    this.db.query('INSERT OR REPLACE INTO otp_codes (email, hash, expires) VALUES ($email, $hash, $expires)').run({ email, hash, expires })
  }

  /** Uses up one attempt and returns the hash to compare with, or null if there is no valid code. */
  takeAttempt(email: string, maxAttempts: number, now: number): Uint8Array | null {
    const row = this.db
      .query<{ hash: Uint8Array }, any>(
        `UPDATE otp_codes SET attempts = attempts + 1
         WHERE email = $email AND used = 0 AND attempts < $maxAttempts AND expires > $now
         RETURNING hash`,
      )
      .get({ email, maxAttempts, now })
    return row?.hash ?? null
  }

  /** Uses up the code and opens the session. The caller has checked that the email has access. */
  login(email: string, admin: boolean, tokenHash: Uint8Array, device: string, now: number): User {
    return this.db.transaction(() => {
      this.db.query('UPDATE otp_codes SET used = 1 WHERE email = $email').run({ email })
      const user = this.db
        .query<{ id: number; alias: string | null }, any>(
          `INSERT INTO users (email, is_admin, created) VALUES ($email, $admin, $now)
           ON CONFLICT (email) DO UPDATE SET is_admin = excluded.is_admin
           RETURNING id, alias`,
        )
        .get({ email, admin, now })!
      this.db
        .query(
          `INSERT INTO sessions (user_id, token_hash, device, created, last_used)
           VALUES ($userId, $tokenHash, $device, $now, $now)`,
        )
        .run({ userId: user.id, tokenHash, device, now })
      return { alias: user.alias ?? '', admin }
    })()
  }

  authenticate(tokenHash: Uint8Array, now: number): Identity | null {
    const row = this.db
      .query<{ sessionId: number; lastUsed: number; userId: number; alias: string | null; admin: number }, any>(
        `SELECT s.id AS sessionId, s.last_used AS lastUsed, u.id AS userId, u.alias, u.is_admin AS admin
         FROM sessions s JOIN users u ON u.id = s.user_id
         WHERE s.token_hash = $tokenHash`,
      )
      .get({ tokenHash })
    if (!row) return null
    const { sessionId, userId } = row
    if (now - row.lastUsed > 60_000) {
      this.db.query('UPDATE sessions SET last_used = $now WHERE id = $sessionId').run({ now, sessionId })
    }
    return { sessionId, userId, alias: row.alias ?? '', admin: row.admin === 1 }
  }

  /**
   * Sets the alias, only once, and adds the user to #general. It cannot be
   * changed: someone else could take the freed alias and pass themselves off as
   * its previous owner.
   */
  setAlias(userId: number, alias: string): 'ok' | 'taken' | 'already_set' {
    return this.db.transaction(() => {
      if (this.db.query('SELECT 1 FROM users WHERE id = $userId AND alias IS NOT NULL').get({ userId })) return 'already_set'
      if (this.db.query('SELECT 1 FROM users WHERE alias = $alias').get({ alias })) return 'taken'
      this.db.query('UPDATE users SET alias = $alias WHERE id = $userId').run({ alias, userId })
      const { id } = this.db.query<{ id: number }, any>('SELECT id FROM channels WHERE name = $name').get({ name: GENERAL_CHANNEL })!
      this.#addMember(id, userId)
      return 'ok'
    })()
  }

  sessions(userId: number, currentId: number): Session[] {
    return this.db
      .query<{ id: number; device: string; created: number; last_used: number }, any>(
        'SELECT id, device, created, last_used FROM sessions WHERE user_id = $userId ORDER BY id',
      )
      .all({ userId })
      .map((s) => ({ ...s, created: iso(s.created), last_used: iso(s.last_used), current: s.id === currentId }))
  }

  /** Closes one of the user's own sessions. Returns false if it does not exist or belongs to someone else. */
  closeSession(userId: number, sessionId: number): boolean {
    return this.db.query('DELETE FROM sessions WHERE id = $sessionId AND user_id = $userId RETURNING id').get({ sessionId, userId }) !== null
  }

  /** The channels the user can see: the public ones and those they are a member of. */
  visibleChannels(userId: number): Channel[] {
    return this.db
      .query<ChannelRow, any>(`${selectChannels} WHERE c.is_private = 0 OR cm.user_id IS NOT NULL ORDER BY c.id`)
      .all({ userId })
      .map(toChannel)
  }

  /** The channels the user is a member of right now. */
  memberChannels(userId: number): Channel[] {
    return this.db.query<ChannelRow, any>(`${selectChannels} WHERE cm.user_id IS NOT NULL ORDER BY c.id`).all({ userId }).map(toChannel)
  }

  /** Creates a channel with the user as owner and only member. Returns false if the name is taken. */
  createChannel(userId: number, name: string, isPrivate: boolean): boolean {
    return this.db.transaction(() => {
      const row = this.db
        .query<{ id: number }, any>(
          `INSERT INTO channels (name, is_private, owner_id) VALUES ($name, $isPrivate, $userId)
           ON CONFLICT (name) DO NOTHING RETURNING id`,
        )
        .get({ name, isPrivate, userId })
      if (!row) return false
      this.#addMember(row.id, userId)
      return true
    })()
  }

  /** A private channel is as good as missing, unless the user is already in. */
  joinChannel(userId: number, name: string): 'ok' | 'not_found' | 'banned' {
    const channel = this.db
      .query<{ id: number; banned: number }, any>(
        `SELECT c.id, EXISTS (SELECT 1 FROM channel_bans b WHERE b.channel_id = c.id AND b.user_id = $userId) AS banned
         FROM channels c
         LEFT JOIN channel_members cm ON cm.channel_id = c.id AND cm.user_id = $userId
         WHERE c.name = $name AND (c.is_private = 0 OR cm.user_id IS NOT NULL)`,
      )
      .get({ userId, name })
    if (!channel) return 'not_found'
    if (channel.banned) return 'banned'
    this.#addMember(channel.id, userId)
    return 'ok'
  }

  leaveChannel(userId: number, name: string): 'ok' | 'not_member' | 'owner' {
    const channel = this.#membership(userId, name)
    if (!channel) return 'not_member'
    if (channel.owner) return 'owner'
    this.#removeMember(channel.id, userId)
    return 'ok'
  }

  /** Who is in a channel, or null if the user is not a member. */
  members(userId: number, name: string): { userId: number; alias: string; owner: boolean }[] | null {
    const channel = this.#membership(userId, name)
    if (!channel) return null
    return this.db
      .query<{ userId: number; alias: string; owner: number }, any>(
        `SELECT u.id AS userId, u.alias, u.id IS c.owner_id AS owner
         FROM channel_members cm
         JOIN channels c ON c.id = cm.channel_id
         JOIN users u ON u.id = cm.user_id
         WHERE cm.channel_id = $id ORDER BY u.alias`,
      )
      .all({ id: channel.id })
      .map((row) => ({ ...row, owner: row.owner === 1 }))
  }

  /**
   * Changes who can be in a channel. Only the owner adds people. Removing and
   * banning is also for the admin, who has to be in the channel. Being banned means
   * not being able to come back, until it is lifted or the owner adds them again.
   */
  changeMember(
    userId: number,
    name: string,
    alias: string,
    change: 'add' | 'remove' | 'ban' | 'unban',
  ): 'ok' | Refusal | 'no_user' | 'owner' | 'admin' {
    return this.db.transaction(() => {
      const channel = this.#membership(userId, name)
      if (!channel) return 'not_member'
      if (change === 'add' ? !channel.owner : !channel.moderator) return 'not_allowed'
      const other = this.findUser(alias)
      if (!other) return 'no_user'
      const row = { channelId: channel.id, userId: other.userId }
      if (change === 'add' || change === 'unban') {
        this.db.query('DELETE FROM channel_bans WHERE channel_id = $channelId AND user_id = $userId').run(row)
        if (change === 'add') this.#addMember(channel.id, other.userId)
        return 'ok'
      }
      if (other.userId === channel.ownerId) return 'owner'
      if (change === 'ban') {
        if (other.admin) return 'admin'
        this.db.query('INSERT OR IGNORE INTO channel_bans (channel_id, user_id) VALUES ($channelId, $userId)').run(row)
      }
      return this.#removeMember(channel.id, other.userId) || change === 'ban' ? 'ok' : 'no_user'
    })()
  }

  findUser(alias: string): { userId: number; email: string; admin: boolean } | null {
    const row = this.db
      .query<{ userId: number; email: string; admin: number }, any>('SELECT id AS userId, email, is_admin AS admin FROM users WHERE alias = $alias')
      .get({ alias })
    return row && { ...row, admin: row.admin === 1 }
  }

  /** What the user can do in a channel, or null if they are not a member. */
  #membership(userId: number, name: string): Membership | null {
    const row = this.db
      .query<{ id: number; ownerId: number | null; admin: number }, any>(
        `SELECT c.id, c.owner_id AS ownerId, u.is_admin AS admin
         FROM channels c
         JOIN channel_members cm ON cm.channel_id = c.id
         JOIN users u ON u.id = cm.user_id
         WHERE c.name = $name AND cm.user_id = $userId`,
      )
      .get({ name, userId })
    if (!row) return null
    const owner = row.ownerId === userId
    return { id: row.id, ownerId: row.ownerId, owner, moderator: owner || row.admin === 1 }
  }

  #addMember(channelId: number, userId: number) {
    // What was said before joining does not count as unread.
    this.db
      .query(
        `INSERT OR IGNORE INTO channel_members (channel_id, user_id, last_read)
         VALUES ($channelId, $userId, (SELECT coalesce(max(id), 0) FROM messages))`,
      )
      .run({ channelId, userId })
  }

  #removeMember(channelId: number, userId: number): boolean {
    return (
      this.db.query('DELETE FROM channel_members WHERE channel_id = $channelId AND user_id = $userId RETURNING user_id').get({ channelId, userId }) !== null
    )
  }

  /** Saves the message only if the sender is a member. If not, returns null, same as if the channel did not exist. */
  addMessage(userId: number, channel: string, text: string, now: number): number | null {
    const row = this.db
      .query<{ id: number }, any>(
        `INSERT INTO messages (channel_id, user_id, text, created)
         SELECT c.id, cm.user_id, $text, $now
         FROM channels c JOIN channel_members cm ON cm.channel_id = c.id
         WHERE c.name = $channel AND cm.user_id = $userId
         RETURNING id`,
      )
      .get({ userId, channel, text, now })
    return row?.id ?? null
  }

  /** Deletes a message: one's own, or anyone's for those who moderate the channel. */
  deleteMessage(userId: number, name: string, id: number, now: number): 'ok' | Refusal | 'not_found' {
    const result = this.db.transaction(() => {
      const channel = this.#membership(userId, name)
      if (!channel) return 'not_member'
      const message = this.db
        .query<{ author: number }, any>('SELECT user_id AS author FROM messages WHERE id = $id AND channel_id = $channelId AND deletes IS NULL')
        .get({ id, channelId: channel.id })
      if (!message) return 'not_found'
      if (message.author !== userId && !channel.moderator) return 'not_allowed'
      this.db.query('DELETE FROM messages WHERE id = $id').run({ id })
      this.db
        .query(`INSERT INTO messages (channel_id, user_id, text, created, deletes) VALUES ($channelId, $userId, '', $now, $id)`)
        .run({ channelId: channel.id, userId, now, id })
      return 'ok'
    })()
    if (result === 'ok') this.#emptyLog()
    return result
  }

  /** Empties the write-ahead log, where the text of a deleted message would otherwise stay for a while. */
  #emptyLog() {
    clearTimeout(this.#emptyLogTimer)
    this.db.run('PRAGMA busy_timeout = 0') // nobody has to wait for this
    const { busy } = this.db.query<{ busy: number }, []>('PRAGMA wal_checkpoint(TRUNCATE)').get()!
    this.db.run(`PRAGMA busy_timeout = ${BUSY_TIMEOUT}`)
    // Another process is reading the database, for example to make a backup.
    if (busy) this.#emptyLogTimer = setTimeout(() => this.#emptyLog(), EMPTY_LOG_RETRY)
  }

  /** Notes how far the user has read. It never goes back. Returns false if they are not a member. */
  markRead(userId: number, name: string, id: number): boolean {
    const channel = this.#membership(userId, name)
    if (!channel) return false
    this.db
      .query(
        `UPDATE channel_members SET last_read = max(last_read, min($id, (SELECT coalesce(max(id), 0) FROM messages)))
         WHERE channel_id = $channelId AND user_id = $userId`,
      )
      .run({ id, channelId: channel.id, userId })
    return true
  }

  /** The latest messages of a channel, oldest first, or null if the user is not a member. */
  history(userId: number, channel: string, limit: number): Message[] | null {
    if (!this.#membership(userId, channel)) return null
    return this.db
      .query<MessageRow, any>(`${selectMessages} AND c.name = $channel AND m.deletes IS NULL ORDER BY m.id DESC LIMIT $limit`)
      .all({ userId, channel, limit })
      .reverse()
      .map(toMessage)
  }

  /** Everything after an id, in the channels the user is a member of right now. */
  messagesAfter(userId: number, after: number, limit: number): Message[] {
    return this.db
      .query<MessageRow, any>(`${selectMessages} AND m.id > $after ORDER BY m.id LIMIT $limit`)
      .all({ userId, after, limit })
      .map(toMessage)
  }

  /** The id of the newest message of any channel: where a stream without history starts. */
  lastMessageId(): number {
    return this.db.query<{ id: number | null }, []>('SELECT max(id) AS id FROM messages').get()!.id ?? 0
  }
}
