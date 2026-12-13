import { createHash, createHmac, randomBytes, randomInt } from 'node:crypto'

const MINUTE = 60_000
export const CODE_TTL = 10 * MINUTE
export const CODE_MAX_ATTEMPTS = 5

export const LIMIT_WINDOW = 60 * MINUTE
export const CODES_PER_EMAIL = 5
export const CODES_PER_IP = 20
export const VERIFICATIONS_PER_IP = 30

/** Private events per user. Leaves plenty of room for fast typing, confirmations and retries. */
export const PRIVATE_WINDOW = MINUTE
export const PRIVATE_PER_USER = 300

export function newCode(): string {
  return randomInt(1_000_000).toString().padStart(6, '0')
}

/**
 * Uses a secret that is not in the database: a plain hash of 6 digits is broken
 * instantly by anyone who gets a copy of it.
 */
export function hashCode(secret: Uint8Array, email: string, code: string): Uint8Array {
  return createHmac('sha256', secret).update(`${email}\0${code}`).digest()
}

export function newToken(): string {
  return randomBytes(32).toString('base64url')
}

/** Plain SHA-256 is enough because the token has 256 random bits. */
export function hashToken(token: string): Uint8Array {
  return createHash('sha256').update(token).digest()
}

/** Counts uses per key in fixed time windows, in memory. */
export class Limiter {
  #uses = new Map<string, { count: number; reset: number }>()
  #nextSweep = 0

  constructor(
    readonly max: number,
    readonly windowMs: number,
  ) {}

  allow(key: string, now: number): boolean {
    if (now >= this.#nextSweep) {
      for (const [k, use] of this.#uses) if (now >= use.reset) this.#uses.delete(k)
      this.#nextSweep = now + this.windowMs
    }
    let use = this.#uses.get(key)
    if (!use || now >= use.reset) {
      use = { count: 0, reset: now + this.windowMs }
      this.#uses.set(key, use)
    }
    if (use.count >= this.max) return false
    use.count++
    return true
  }
}

/**
 * The address that limits apply to. Behind a proxy every connection comes from it,
 * and the last address of X-Forwarded-For is the one that the proxy has seen.
 * Anyone else can make that header up, so it only counts if it comes from a proxy
 * of ours.
 */
export function clientIp(peer: string, forwardedFor: string | null, trustedProxies: string[]): string {
  const last = forwardedFor?.split(',').at(-1)?.trim()
  return last && trustedProxies.includes(peer.replace(/^::ffff:/i, '')) ? last : peer
}

/** Groups IPv6 addresses by /64, which is what a single customer usually gets. */
export function ipKey(address: string): string {
  const v4 = /^(?:::ffff:)?(\d+\.\d+\.\d+\.\d+)$/i.exec(address)
  if (v4) return v4[1]!
  const [start = '', end = ''] = address.split('%')[0]!.split('::')
  const head = start ? start.split(':') : []
  const tail = end ? end.split(':') : []
  const groups = [...head, ...Array(Math.max(8 - head.length - tail.length, 0)).fill('0'), ...tail]
  return `${groups.slice(0, 4).map((group) => parseInt(group, 16).toString(16)).join(':')}::/64`
}
