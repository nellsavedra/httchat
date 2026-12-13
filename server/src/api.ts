// JSON types of the API. The Go client has its own copy in internal/api: if you
// change something here, change it there too.

/**
 * Version of this API. It goes up when older clients stop working with it, and only
 * then: a client refuses to connect to a server with another version.
 */
export const API_VERSION = 1

/** Set in the image of each release; see Dockerfile. */
export const SERVER_VERSION = process.env.HTTCHAT_VERSION || 'dev'

/**
 * What tells a client that there is an httchat server here. It has to stay the same in
 * every version. The version only says which release it is: clients look at api.
 */
export type ServerInfo = { name: 'httchat'; api: number; version: string }

/** Channel everyone joins when they pick an alias. */
export const GENERAL_CHANNEL = 'general'

export const MAX_MESSAGE_LENGTH = 4000

/**
 * Longest payload of a private event: a message of maximum length with everything
 * JSON-escaped (\uXXXX), encrypted and in base64, plus some room.
 */
export const MAX_PRIVATE_PAYLOAD = 40_000

/** What each person sees of their own account. `alias` is empty until they pick one. */
export type User = { alias: string; admin: boolean }

export type Session = { id: number; device: string; created: string; last_used: string; current: boolean }

/**
 * Carries the sender's alias, never their email. Deleting a message creates another
 * one without text, whose `deletes` is the id of the first: that way it reaches
 * everyone like any other message, also those who were not connected.
 */
export type Message = { id: number; channel: string; alias: string; text: string; created: string; deletes?: number }

/**
 * `owner` is an alias, empty for channels that belong to nobody, like #general.
 * `last_read` is the last message the user has seen, on any of their devices.
 */
export type Channel = { name: string; private: boolean; owner: string; member: boolean; last_read: number }

export type Member = { alias: string; owner: boolean; online: boolean }

/** Someone who has tried to log in and waits for the admin to let them in. Only the admin sees these. */
export type AdmissionRequest = { email: string; requested: string }

export const PRIVATE_KINDS = ['open', 'accept', 'message', 'close'] as const

/**
 * A step of a private conversation, which the server relays without storing it or
 * being able to read it. `conversation` is an id picked by whoever opens it.
 */
export type PrivateEvent = { from: string; conversation: string; kind: (typeof PRIVATE_KINDS)[number]; payload: string }

export type ErrorCode =
  | 'unauthorized'
  | 'alias_required'
  | 'invalid_code'
  | 'alias_taken'
  | 'alias_already_set'
  | 'channel_taken'
  | 'not_owner'
  | 'not_admin'
  | 'banned'
  | 'owner_cannot_leave'
  | 'offline'
  | 'rate_limited'
  | 'not_found'
  | 'bad_request'
  | 'internal'

/** An error that is shown to whoever made the request. */
export class ApiError extends Error {
  constructor(
    readonly status: 400 | 401 | 403 | 404 | 409 | 429,
    readonly code: ErrorCode,
    message: string,
  ) {
    super(message)
  }
}
