import { MAX_MESSAGE_LENGTH } from './api.ts'
import { createApp, type AppOptions } from './app.ts'
import { clientIp } from './auth.ts'
import type { Config } from './config.ts'
import type { SendCode } from './email.ts'
import { Store } from './store.ts'
import { Hub } from './stream.ts'

/** Leaves room for a message of maximum length with everything JSON-escaped (\uXXXX\uXXXX). */
const MAX_BODY = 12 * MAX_MESSAGE_LENGTH + 1024

const HEARTBEAT = 15_000

type Options = Partial<Pick<AppOptions, 'log' | 'console' | 'sendCode' | 'now' | 'heartbeatMs'>>

const noSender: SendCode = async () => {
  throw new Error('there is nothing set up to send emails')
}

export function startServer(config: Config, options: Options = {}) {
  const store = new Store(config.db)
  store.syncAdmin(config.admin_email)
  const hub = new Hub()
  const heartbeatMs = options.heartbeatMs ?? HEARTBEAT
  const app = createApp({
    config,
    store,
    hub,
    log: options.log ?? ((line) => console.error(`${new Date().toISOString()} ${line}`)),
    console: options.console ?? console.log,
    sendCode: options.sendCode ?? noSender,
    now: options.now ?? Date.now,
    heartbeatMs,
  })
  const server = Bun.serve({
    hostname: config.host,
    port: config.port,
    maxRequestBodySize: MAX_BODY,
    // By default Bun drops connections after 10 s without traffic, before the first heartbeat.
    idleTimeout: Math.ceil((4 * heartbeatMs) / 1000),
    fetch: (request, server) => {
      const peer = server.requestIP(request)?.address ?? ''
      return app.fetch(request, { ip: clientIp(peer, request.headers.get('X-Forwarded-For'), config.trusted_proxies) })
    },
  })
  return {
    url: server.url.origin,
    config,
    store,
    hub,
    async stop() {
      await server.stop(true)
      store.close()
    },
  }
}
