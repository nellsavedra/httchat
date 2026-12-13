# httchat

An IRC-like chat for the terminal, over HTTP. People log in with their email and a
one-time code, an admin decides who gets in, and there are public and private
channels. Private conversations between two people are end-to-end encrypted and
never stored anywhere.

The server is TypeScript (Hono on Bun) and the client is a Go TUI (Bubble Tea).

## Install the client

macOS and Linux, with [Homebrew](https://brew.sh):

```sh
brew install nellsavedra/tap/httchat
```

Windows: download the `.zip` from the [latest release](https://github.com/nellsavedra/httchat/releases/latest).
With Go 1.26 or later, on any system:

```sh
go install github.com/nellsavedra/httchat/cmd/httchat@latest
```

## Use it

```sh
httchat                    # asks for the server the first time, then remembers it
httchat --profile work     # another account, with its own server and session
```

Inside, `/help` lists the commands. The ones from IRC work too: `/join`, `/msg`,
`/me`, `/list`, `/names`, `/part`. Tab completes aliases, channels and commands,
and Alt+1…9 changes window.

## What is stored

| | Stored on the server | The server admin can read it |
|---|---|---|
| Public channel | Yes | Yes |
| Private channel | Yes | Yes |
| Private conversation | No | No, if both people compare the verification code |

The server stores only hashes of session tokens and login codes, never writes
messages or codes to its logs, and shows other people your alias, never your email.
The full design is in [docs/design.md](docs/design.md).

## Run a server

You need Docker, a reverse proxy that does HTTPS, and a [Resend](https://resend.com)
account to send the login codes. Next to [docker-compose.yml](docker-compose.yml),
create a `.env` file:

```sh
# The admin, who lets people in
ADMIN_EMAIL=you@example.com
# A sender of a domain verified in Resend
EMAIL_FROM="httchat <login@example.com>"
RESEND_API_KEY=re_...
# The address the proxy connects from, as the server sees it
PROXY_IP=172.18.0.1
# Optional: a release such as 0.2.0; the latest one by default
HTTCHAT_VERSION=
```

Then `docker compose up -d`. The proxy has to go straight to port 4488: with
another proxy in between, every client would look like the same one and share the
same rate limits. If the proxy can ask for a login of its own, turn it off for
this address: httchat has its own.

The database lives in the `data` volume. A snapshot of the whole volume is a valid
backup, even while the server runs.

## Development

Server, from `server/` (needs [Bun](https://bun.sh)):

```sh
bun install
cp httchat.example.json httchat.json   # then set your email as admin_email
bun start                              # login codes show up here, not by email
bun test && bun check
```

Client, from the root (needs Go):

```sh
go run ./cmd/httchat --server localhost:4488
go test ./...                          # starts the real server, so it needs Bun too
```

A tag such as `v0.2.0` makes a release with GitHub Actions: the client for every
system, its Homebrew cask and the image of the server
(`ghcr.io/nellsavedra/httchat`).

## License

[MIT](LICENSE)
