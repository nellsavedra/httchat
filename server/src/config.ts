import { readFileSync } from 'node:fs'
import { isIP } from 'node:net'

export type Config = {
  host: string
  port: number
  db: string
  /** Always has access, and decides who else does from the chat. */
  admin_email: string
  /** Prints login codes to the console instead of sending emails. */
  dev: boolean
  /** Sender of the login codes: `user@domain` or `Name <user@domain>`. Not used in development. */
  email_from: string
  /** Addresses of the reverse proxies whose X-Forwarded-For can be believed. */
  trusted_proxies: string[]
}

const defaults: Config = {
  host: '127.0.0.1',
  port: 4488,
  db: 'httchat.db',
  admin_email: '',
  dev: false,
  email_from: '',
  trusted_proxies: [],
}

export function loadConfig(path: string): Config {
  let raw: unknown
  try {
    raw = JSON.parse(readFileSync(path, 'utf8'))
  } catch (error) {
    throw new Error(`cannot read ${path}: ${(error as Error).message}`)
  }
  try {
    return parseConfig(raw)
  } catch (error) {
    throw new Error(`${path}: ${(error as Error).message}`)
  }
}

export function parseConfig(raw: unknown): Config {
  if (typeof raw !== 'object' || raw === null) throw new Error('must be a JSON object')
  const unknown = Object.keys(raw).filter((key) => !(key in defaults))
  if (unknown.length > 0) throw new Error(`unknown option ${unknown.join(', ')}`)
  const config = { ...defaults, ...raw } as Record<keyof Config, unknown>

  const { host, port, db, dev, email_from, trusted_proxies } = config
  if (typeof host !== 'string' || host === '') throw new Error('host must be a string')
  if (typeof port !== 'number' || !Number.isInteger(port) || port < 0 || port > 65535) throw new Error('port is not a valid port')
  if (typeof db !== 'string' || db === '') throw new Error('db must be a path')
  if (typeof dev !== 'boolean') throw new Error('dev must be true or false')
  if (typeof email_from !== 'string') throw new Error('email_from must be a string')
  if (!dev && !normalizeEmail(/^[^<>\r\n]*<([^<>]+)>$/.exec(email_from)?.[1] ?? email_from)) {
    throw new Error('email_from must be the sender of the login codes, like "httchat <login@example.com>" (or use "dev": true)')
  }

  if (!Array.isArray(trusted_proxies) || !trusted_proxies.every((address) => typeof address === 'string' && isIP(address))) {
    throw new Error('trusted_proxies must be a list of IP addresses')
  }

  const admin_email = normalizeEmail(config.admin_email)
  if (!admin_email) throw new Error('admin_email is not a valid email')
  return {
    host,
    port,
    db,
    admin_email,
    dev,
    email_from,
    trusted_proxies,
  }
}

const emailPattern = /^[a-z0-9.!#$%&'*+/=?^_`{|}~-]+@[a-z0-9-]+(\.[a-z0-9-]+)+$/

/** Returns the email in lowercase, or null if it is not valid. */
export function normalizeEmail(value: unknown): string | null {
  if (typeof value !== 'string') return null
  const email = value.trim()
  // Visible ASCII only, and before lowercasing: U+212A (the Kelvin sign) becomes
  // "k", so two different emails would end up being the same one.
  if (email.length > 254 || !/^[\x21-\x7e]+$/.test(email)) return null
  const lower = email.toLowerCase()
  return emailPattern.test(lower) ? lower : null
}
