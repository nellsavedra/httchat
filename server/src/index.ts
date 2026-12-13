import { parseArgs } from 'node:util'
import { loadConfig } from './config.ts'
import { resendSender } from './email.ts'
import { startServer } from './server.ts'

try {
  const { values } = parseArgs({ options: { config: { type: 'string', default: 'httchat.json' } } })
  const config = loadConfig(values.config)
  // Bun reads it from server/.env, which is not in the repository.
  const apiKey = process.env.RESEND_API_KEY ?? ''
  if (!config.dev && !apiKey) throw new Error('RESEND_API_KEY is missing: put it in server/.env, or use "dev": true')
  const server = startServer(config, config.dev ? {} : { sendCode: resendSender(apiKey, config.email_from) })
  console.log(`httchat listening on ${server.url} (Ctrl+C to stop)`)
  if (!['127.0.0.1', '::1', 'localhost'].includes(config.host) && config.trusted_proxies.length === 0) {
    console.warn('Warning: reachable from other machines without HTTPS; tokens travel unencrypted.')
  }
  for (const signal of ['SIGINT', 'SIGTERM'] as const) {
    process.on(signal, async () => {
      await server.stop()
      process.exit(0)
    })
  }
} catch (error) {
  console.error(`httchat-server: ${(error as Error).message}`)
  process.exit(1)
}
