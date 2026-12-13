// Puts a release of the server in production with Dokploy, and waits until it runs:
//
//   bun run deploy          the latest release
//   bun run deploy 0.2.0    that one, also to go back to an older one
//
// A release is made by pushing a tag such as v0.2.0: see .github/workflows/release.yml.
// This sets HTTCHAT_VERSION in the environment of the compose service, which says
// what image docker-compose.yml uses.
//
// It needs these in server/.env, and the API key of Dokploy in the macOS keychain,
// as "dokploy-api":
//   DOKPLOY_URL         for example, https://dokploy.example.com
//   DOKPLOY_COMPOSE_ID  the id of the compose service
//   DEPLOY_SERVER_URL   the deployed server, to check that it answers
import { execFileSync } from 'node:child_process'

const REPOSITORY = 'nellsavedra/httchat'
const API = `${setting('DOKPLOY_URL')}/api/`
const COMPOSE_ID = setting('DOKPLOY_COMPOSE_ID')
const SERVER = setting('DEPLOY_SERVER_URL')

type Deployment = { deploymentId: string; status: string }

function fail(message: string): never {
  console.error(message)
  process.exit(1)
}

function setting(name: string): string {
  return process.env[name]?.replace(/\/+$/, '') || fail(`${name} is missing: put it in server/.env`)
}

async function json<T>(url: string, init?: RequestInit): Promise<T> {
  const res = await fetch(url, init)
  if (!res.ok) fail(`${new URL(url).host} answered ${res.status} to ${new URL(url).pathname}`)
  return (await res.json().catch(() => null)) as T
}

async function latestRelease(): Promise<string> {
  const release = await json<{ tag_name: string }>(`https://api.github.com/repos/${REPOSITORY}/releases/latest`)
  return release.tag_name
}

// The image is public, so anyone can ask the registry for it.
async function imageExists(version: string): Promise<boolean> {
  const { token } = await json<{ token: string }>(`https://ghcr.io/token?scope=repository:${REPOSITORY}:pull`)
  const res = await fetch(`https://ghcr.io/v2/${REPOSITORY}/manifests/${version}`, {
    method: 'HEAD',
    headers: {
      Authorization: `Bearer ${token}`,
      Accept: 'application/vnd.oci.image.index.v1+json, application/vnd.docker.distribution.manifest.list.v2+json',
    },
  })
  return res.ok
}

// It replaces the variable if it is there, and keeps everything else as it is.
function withVariable(env: string, name: string, value: string): string {
  const lines = env.split('\n').filter((line) => line.trim() && !line.startsWith(`${name}=`))
  return [...lines, `${name}=${value}`].join('\n')
}

const version = (process.argv[2] || (await latestRelease())).replace(/^v/, '')
if (!/^\d+\.\d+\.\d+$/.test(version)) fail(`"${version}" is not a version, like 0.2.0`)
if (!(await imageExists(version))) fail(`There is no image for ${version}: is its release finished on GitHub?`)

const key = execFileSync('security', ['find-generic-password', '-s', 'dokploy-api', '-w'], { encoding: 'utf8' }).trim()
const dokploy = <T>(path: string, body?: unknown) =>
  json<T>(API + path, {
    method: body ? 'POST' : 'GET',
    headers: { 'x-api-key': key, 'Content-Type': 'application/json' },
    body: body ? JSON.stringify(body) : undefined,
  })
const deployments = () => dokploy<Deployment[]>(`deployment.allByCompose?composeId=${COMPOSE_ID}`)

const { env } = await dokploy<{ env: string | null }>(`compose.one?composeId=${COMPOSE_ID}`)
await dokploy('compose.saveEnvironment', { composeId: COMPOSE_ID, env: withVariable(env ?? '', 'HTTCHAT_VERSION', version) })

const before = new Set((await deployments()).map(({ deploymentId }) => deploymentId))
await dokploy('compose.deploy', { composeId: COMPOSE_ID, title: `bun run deploy ${version}` })

let deployment: Deployment | undefined
for (let i = 0; i < 150 && !['done', 'error'].includes(deployment?.status ?? ''); i++) {
  await Bun.sleep(2000)
  deployment = (await deployments()).find(({ deploymentId }) => !before.has(deploymentId))
}
if (deployment?.status !== 'done') fail(`The deployment ended as "${deployment?.status}": see its log in Dokploy.`)

let running = ''
for (let i = 0; i < 30 && running !== version; i++) {
  await Bun.sleep(1000)
  running = await fetch(`${SERVER}/v1/server`, { signal: AbortSignal.timeout(2000) })
    .then((res) => res.json())
    .then((info) => (info as { version?: string }).version ?? '', () => '')
}
if (running !== version) fail(`Dokploy finished, but the server runs "${running || 'nothing'}" instead of ${version}.`)
console.log(`Deployed: ${version} is running.`)
