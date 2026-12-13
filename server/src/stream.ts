import type { Context } from 'hono'
import { streamSSE } from 'hono/streaming'
import type { PrivateEvent } from './api.ts'
import { type Store } from './store.ts'

const BATCH = 200

/** Private events that a connection can have waiting before new ones are refused. */
export const MAX_QUEUE = 100

type Connection = { userId: number; wake: () => void; queue: PrivateEvent[] }

/**
 * Knows the open streams. When something changes in the database it only wakes them
 * up: each one reads its messages from there, which is where channel membership is
 * checked. Private events are the exception: they exist nowhere else, so they wait
 * in the memory of each connection until it sends them.
 */
export class Hub {
  #connections = new Set<Connection>()

  connect(userId: number, wake: () => void) {
    const connection: Connection = { userId, wake, queue: [] }
    this.#connections.add(connection)
    return { queue: connection.queue, disconnect: () => void this.#connections.delete(connection) }
  }

  /** Without a user, wakes everyone. */
  wake(user?: number) {
    for (const { userId, wake } of this.#connections) if (user === undefined || user === userId) wake()
  }

  online(userId: number): boolean {
    for (const connection of this.#connections) if (connection.userId === userId) return true
    return false
  }

  /** Hands the event to every connection of the user. Returns false if none could take it. */
  send(userId: number, event: PrivateEvent): boolean {
    let taken = false
    for (const { userId: id, queue, wake } of this.#connections) {
      if (id !== userId || queue.length >= MAX_QUEUE) continue
      queue.push(event)
      wake()
      taken = true
    }
    return taken
  }

  get size() {
    return this.#connections.size
  }
}

type StreamOptions = {
  store: Store
  hub: Hub
  userId: number
  tokenHash: Uint8Array
  /** The last message id the client has. Without it, the stream starts with whatever comes next. */
  after: number | null
  heartbeatMs: number
  now: () => number
  onError: (error: unknown) => void
}

/**
 * Sends over SSE, from all the channels of the user:
 *
 * - `channels`: the channels they are a member of, at the start and whenever the list changes.
 * - `message`: the messages after `after`, and then new ones as they arrive.
 * - `requests`: who is waiting to be let in. Only for the admin.
 * - `private`: steps of private conversations. Without an id, because they cannot be asked for again.
 *
 * The id of an event is what the client has to send as `after` to resume from there.
 */
export function streamMessages(c: Context, options: StreamOptions) {
  const { store, hub, userId, tokenHash, after, heartbeatMs, now, onError } = options
  return streamSSE(c, async (stream) => {
    let changed = false
    let wakeUp = () => {}
    // Before the first query: otherwise a message saved in between would never
    // trigger a wake-up.
    const { queue, disconnect } = hub.connect(userId, () => {
      changed = true
      wakeUp()
    })
    stream.onAbort(() => wakeUp())
    try {
      let last = after ?? store.lastMessageId()
      let sentChannels = ''
      let sentRequests = '[]'
      await stream.write(': connected\n\n')
      while (!stream.aborted) {
        changed = false
        // On every pass: the session may have been closed while the stream is open.
        const me = store.authenticate(tokenHash, now())
        if (!me) return
        // Everything is read at once, so the list of channels matches the messages.
        const channels = JSON.stringify(store.memberChannels(userId))
        const batch = store.messagesAfter(userId, last, BATCH)
        const newest = store.lastMessageId()
        const requests = me.admin ? JSON.stringify(store.pendingAdmissions()) : '[]'
        const events = queue.splice(0)

        if (channels !== sentChannels) {
          await stream.writeSSE({ event: 'channels', id: String(last), data: channels })
          sentChannels = channels
        }
        if (requests !== sentRequests) {
          await stream.writeSSE({ event: 'requests', data: requests })
          sentRequests = requests
        }
        for (const message of batch) {
          // write waits for the client to read, so a slow one does not use up memory.
          await stream.writeSSE({ event: 'message', id: String(message.id), data: JSON.stringify(message) })
          // write does not fail if the client has gone, and an abort during the
          // batch finds nothing to wake up.
          if (stream.aborted) return
          last = message.id
        }
        for (const event of events) {
          await stream.writeSSE({ event: 'private', data: JSON.stringify(event) })
          if (stream.aborted) return
        }
        // Skips what was said in other channels: whoever joins one later loads its
        // history instead of receiving it here as if it were new.
        if (batch.length < BATCH) last = Math.max(last, newest)
        if (changed || batch.length === BATCH) continue
        // If the client left during one of the writes above, nothing else would wake this up.
        if (stream.aborted) return

        let timer: Timer | undefined
        await new Promise<void>((resolve) => {
          wakeUp = resolve
          timer = setTimeout(resolve, heartbeatMs)
        })
        clearTimeout(timer)
        if (!changed && !stream.aborted) await stream.write(': heartbeat\n\n')
      }
    } catch (error) {
      onError(error)
    } finally {
      disconnect()
    }
  })
}
