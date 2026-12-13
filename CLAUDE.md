# httchat

An IRC-like terminal chat over HTTP: a TypeScript server (Hono on Bun) and a TUI client in Go. The name comes from HTTP + chat.

Everything in this project is written in English: code, comments, user-facing text, docs and commit messages.

The full design is in @docs/design.md. Read it before writing code.

## Status

- **Now:** steps 1, 2 and 3 of 4 finished on 2026-12-10 (login, public and private channels, encrypted private conversations, moderation, unread messages). Step 4: the server is in production with login codes by email, and since 2026-12-13 this repository is public, with release v0.1.0 (`brew install nellsavedra/tap/httchat`) running in production.
- **Next:** the last part of step 4 of 4: a test with a second person.

Update this section after finishing each step.

## Commands

Server, from `server/` (needs Bun):

```sh
bun install
cp httchat.example.json httchat.json   # then set your email as admin_email
bun start                              # login codes show up here
bun test && bun check
```

To send the codes by email instead, with Resend: put `RESEND_API_KEY=...` in `server/.env` and set `"dev": false` and `email_from` in `httchat.json`. Until a domain is verified in Resend, the sender has to be `onboarding@resend.dev` and emails only reach the owner of the Resend account.

Releases: pushing a tag such as `v0.2.0` makes GitHub Actions publish the client for every system, its cask in the tap `nellsavedra/homebrew-tap` and the image `ghcr.io/nellsavedra/httchat` (see `.github/workflows/release.yml` and `.goreleaser.yaml`). Then, from `server/`, `bun run deploy` puts the latest release in production with Dokploy, and `bun run deploy 0.1.0` a given one. The settings it needs are in `server/scripts/deploy.ts`.

This repository is public: the address of the production server, and anything about where it runs, go in `CLAUDE.local.md` or `server/.env`, which are not in git.

Client, from the root (needs Go):

```sh
go run ./cmd/httchat                   # asks for the server the first time
go run ./cmd/httchat --profile <name>  # another account, with its own server
go run ./cmd/httchat --server localhost:4488    # only for this run
go test ./...                          # starts the real server, so it needs Bun too
```

## Rules that are never broken

1. The server checks channel membership on **every** read and write, including history, search and the SSE stream.
2. Private conversations are never stored: not in the database, not in logs, not on the client's disk.
3. Message content and OTP codes are never written to logs. Only exception: in development mode, the OTP code shows up in the server console.
4. The server stores only the hash of session tokens and OTP codes, never the value.
5. Other users see the alias, never the email. Only exception: the admin sees the email of whoever asks to join.
6. No home-made cryptography: use a proven library.

Every permission rule has a test that checks that whoever should not have access gets an error.
