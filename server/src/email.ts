import { CODE_TTL } from './auth.ts'

/** Delivers a login code. Rejects if it could not be sent. */
export type SendCode = (email: string, code: string) => Promise<void>

const RESEND_URL = 'https://api.resend.com/emails'
const TIMEOUT = 10_000

/** Sends the codes by email through Resend (https://resend.com). */
export function resendSender(apiKey: string, from: string, url = RESEND_URL): SendCode {
  return async (email, code) => {
    const response = await fetch(url, {
      method: 'POST',
      headers: { Authorization: `Bearer ${apiKey}`, 'Content-Type': 'application/json' },
      body: JSON.stringify({
        from,
        to: [email],
        subject: `Your httchat code: ${code}`,
        text: [
          `Your code to log in to httchat is ${code}`,
          `It is valid for ${CODE_TTL / 60_000} minutes and can be used once.`,
          'If you did not ask for it, ignore this email: nobody can log in without the code.',
        ].join('\n\n'),
      }),
      signal: AbortSignal.timeout(TIMEOUT),
    })
    if (!response.ok) throw new Error(`Resend answered ${response.status}: ${await reason(response)}`)
  }
}

/** What Resend says about the error, without the email addresses it mentions: this goes to the logs. */
async function reason(response: Response): Promise<string> {
  const body = (await response.json().catch(() => null)) as { message?: unknown } | null
  const message = typeof body?.message === 'string' ? body.message : 'unknown error'
  return message.replace(/[^\s()<>"']+@[^\s()<>"']+/g, '[email]').slice(0, 300)
}
