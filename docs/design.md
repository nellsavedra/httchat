# httchat design

Date: 2026-12-10. Three levels of certainty:

- **Agreed:** the user asked for it or accepted the recommendation.
- **Technical proposal:** an implementation detail not discussed with the user. It can change if there is a reason.
- **Open:** still to be decided.

## Why build our own

We looked at the alternatives and none of them fit:

- **marchat** (Go, WebSocket, v1.3.11, checked in the code): it only tells admins and users apart, has no private channels and does not verify identities. Anyone can join with a free name and receive that person's recent direct messages. On connecting, it sends up to 50 recent messages from all channels.
- **EchoHub** (.NET, SignalR, checked in the documentation): it has four roles and encrypted rooms, but it is a very small project (3 stars).
- **hack.chat, iamb (Matrix), ntfy:** they solve a different problem.

## Agreed

### User requirements

- One admin.
- Public and private channels.
- Private conversations between two people, ephemeral: not stored in the database, only in each participant's memory.
- TUI client.
- Login with email and an OTP code, so no passwords are stored.
- Everything in the project is in English.

### Architecture

- **Server:** TypeScript with Hono on Bun. It was started in Go and changed that same day (2026-12-10), because the user is more at home in JS.
- **Client:** Go, with a Bubble Tea TUI. It only talks HTTP to the server, so it does not depend on the server's language.
- **Database:** SQLite.
- **Transport:** HTTP to send and SSE to receive. It is simpler than WebSocket and can be tried with `curl`.

### Roles and access

- The admin's email is set in the server configuration. That account is admin when it logs in.
- Each channel has an owner, who invites and removes people.
- The owner of a channel and the admin can delete other people's messages in it.
- Nobody gets in without the admin's permission. Whoever tries to log in without it appears in the admin's chat, who accepts or declines them from there.

### Login

1. The user types their email and receives a 6-digit code, valid for 10 minutes and for a single use.
2. The server exchanges it for a session token, which the client keeps in the system keychain.
3. At most 5 attempts per code, and code requests limited per email and per IP.
4. The user can see their sessions and close any of them.

The emails are sent with Resend. In development the code shows up in the server console, without sending emails.

### What is stored and who can read it

| | Stored in the DB | The server admin can read it |
|---|---|---|
| Public channel | Yes | Yes |
| Private channel | Yes | Yes |
| Private conversation | No | No, if the participants compare the verification code |

Channel messages are numbered. On reconnecting, the client asks for "everything since the last one I have". The same number is used for unread messages.

### Private conversations

They have their own path in the code: they are not a private channel with two people.

1. When the conversation opens, each client creates a temporary key in memory.
2. The clients exchange only their public keys. The server relays ciphertext.
3. When it closes, the keys and the messages are gone.

- **Verification:** the TUI shows a short code that both people can compare through another channel, to detect whether the server swapped the keys.
- **The other person is offline:** the TUI says so and sends nothing.
- **Network drops:** the client keeps what it sent in memory and retries until the other side confirms.
- **Devices:** in v1, each conversation lives only on the device where it was opened.

Accepted limits: the server knows who talks to whom, when, and roughly how long each message is; the other person can copy the text; the admin cannot review a reported message, only block users.

## Technical proposal

### Libraries

Versions checked on 2026-12-10:

| Use | Module | Version |
|---|---|---|
| TUI | `charm.land/bubbletea/v2`, `charm.land/lipgloss/v2`, `charm.land/bubbles/v2` | v2.3.0, v2.1.1, v2.2.2 |
| HTTP server and SSE | `hono` (npm) | 4.13.23 |
| SQLite | `bun:sqlite`, built into Bun | Bun 1.4.2 |
| Conversation encryption | `github.com/flynn/noise`, with a recent `golang.org/x/crypto` | v1.1.0, v0.61.0 |
| System keychain | `github.com/zalando/go-keyring` | v0.2.8 |

Hono 5 came out on 2026-12-08; we stay on 4 until the new one has settled. The server does not need the encryption library: the clients encrypt the conversations.

The Charm modules need Go 1.26. From Go 1.21 on, `go` downloads the newer version by itself, unless `GOTOOLCHAIN` prevents it.

### Tables

- `users`: id, email (unique), alias (unique), is_admin, created.
- `admissions`: email, status (`pending`, `accepted` or `declined`), created.
- `otp_codes`: email, hash, expires, attempts, used.
- `sessions`: id, user_id, token_hash, device, created, last_used.
- `channels`: id, name (unique), is_private, owner_id.
- `channel_members`: channel_id, user_id, last_read.
- `channel_bans`: channel_id, user_id.
- `messages`: id (increasing), channel_id, user_id, text, created, deletes.

There is no table for private conversations, on purpose.

### Security details

- **Response when requesting a code:** always the same, whether or not the email exists. That way nobody can find out who has an account.
- **Asking to join:** requesting a code without access leaves a request for the admin, once per email and with 50 waiting at most. Accepting it (`/accept <email>`) sends the code right away, because that person is still at the screen that asks for it. The admin can also accept someone who has not asked. Declining closes their sessions, and asking again does not bother the admin any more.
- **Emails:** the code is sent after answering the request and only to people with access. If it fails, the log says why, without the address or the code. The Resend dashboard does show both. The API key is in the environment, never in the configuration file or the repository.
- **OTP hash:** HMAC with a server secret. A plain hash of 6 digits is broken instantly if the database leaks. The secret changes on every start and is never stored: restarting the server invalidates pending codes.
- **Session token:** 256 random bits. In the keychain it is tied to the server address, so it is never sent to another one.
- **Changing servers:** the client starts over with nothing from the previous one in memory, and what was still in flight can only reach the server it was meant for.
- **Limits:** 5 codes per hour per email, 20 per hour per IP, and 30 verifications per hour per IP. Behind a proxy, the IP is the last one of `X-Forwarded-For`, and only if the connection comes from one of `trusted_proxies`: anyone else can make that header up.
- **Alias:** picked once, ASCII only, and never changed. Otherwise someone else could take the freed alias and pass themselves off as its previous owner.
- **Unencrypted HTTP:** the client only accepts `http://` to the same machine. For any other server it requires `https://`.
- **Verification code:** cutting a hash down to 6 digits is not enough, because the server could look for keys that give the same code. It has 80 bits; see "Private conversation protocol".
- **Message text:** the TUI removes control characters and ANSI escape sequences before drawing them. Otherwise a message could tamper with another user's terminal.

### Channels

- Any user can create public and private channels. Names have 2 to 30 characters: `a-z`, `0-9`, `_` and `-`.
- Whoever creates a channel owns it: they add and remove people, and cannot leave it. `#general` belongs to nobody, so only the admin moderates it.
- Anyone can join a public channel, and has to join it to read it. Someone removed from a public channel can join again, unless they are banned.
- For non-members, a private channel gives the same 404 as a missing one on every route. The only thing that reveals one is trying to create another with the same name.
- The admin has no special access to channels through the API: they moderate only the ones they are in.

### Moderation

| | Who can do it |
|---|---|
| Delete one's own message | Anyone who is still in the channel |
| Delete someone else's message | The owner of the channel and the admin |
| Remove, ban and unban (`/kick`, `/ban`, `/unban`) | The owner of the channel and the admin |
| Add people (`/invite`) | The owner of the channel |
| Block from all of httchat (`/block`, `/unblock`) | The admin |

- **Deleting:** the row is deleted, and a new message without text says in `deletes` which one it was. That way it reaches everyone in order, like any other message, also those who were not connected. SQLite overwrites the text (`secure_delete`) and the write-ahead log is emptied right away, or as soon as no other process is reading the database. Backups made before still have it.
- **Which message:** the client picks it among those it shows, by alias and some whole words from it, and sends its id. It cannot be undone, so when in doubt it deletes nothing: messages that have not been seen yet do not count, and one's own last message has to have come back from the server.
- **Banning:** the person is removed and cannot join again until it is lifted or the owner adds them. Neither the owner of the channel nor the admin can be banned. A private channel still answers them with a 404.
- **Blocking:** it is the same as declining their request to join, so a single table says who has access. It closes their sessions, and their messages stay.

### Unread messages

- `last_read` is the id of the last message the person has seen in each channel. It never goes back, and it starts at the newest message when they join.
- The client counts the messages after that id that are not theirs, among those it has in memory. From 100 on it shows `99+`.
- A channel counts as read when it is on screen, scrolled to the end and with the terminal in front (if it reports the focus). The client tells the server every 2 seconds at most. What was read in the last 2 seconds before quitting may show up as unread.
- The mark travels in the `channels` event, so reading something on one device clears it on the others.
- Private conversations keep their count in memory, like everything else about them.

### Message stream

- A single SSE stream per client for everything: `GET /v1/stream?after=<last id>`. Without `after` it starts from now.
- Types of event:
  - `channels`: the channels the user is in and how far they have read in each one. It is the first event of each connection and is sent again whenever any of that changes.
  - `message`: a message of any of those channels, or the notice that one has been deleted.
  - `requests`: the people waiting to be let in, only for the admin.
  - `private`: a step of a private conversation.
- The client resumes from the `id` of the last event. The one of `channels` is never ahead of the messages already sent, and `private` and `requests` have none.
- The client loads the history of a channel when it shows up in the list, after the stream is open, and drops repeated messages by id. That way nothing is lost in between.
- The internal "something is new" signal carries no messages. Each stream reads them from the database, and that query checks membership. So removing someone stops their reads even with the stream open.
- Private events are the exception: they do not go through the database, so they wait in the memory of each connection, 100 at most. The session is checked again before sending them.
- The client ignores event types it does not know, so later steps can add more.

### Private conversation protocol

The server only relays: `POST /v1/private/:alias` with `conversation`, `kind` and `payload`. It adds who sends it and passes it to every client the other person has open, or answers `offline` if there is none. It does not know which conversations exist, so restarting it does not end them. Each user can send 300 steps per minute.

The rest is in the clients, in `internal/private`:

- **Keys:** a Noise `NN_25519_ChaChaPoly_BLAKE2s` handshake, with new keys for each conversation. `open` carries the first half and `accept` the second one. Both aliases and the conversation id are part of it, so the server cannot connect two people who think they are talking to someone else.
- **Verification code:** 80 bits of the handshake hash, as `ABCD-EFGH-IJKL-MNOP`. There is no previous commitment: to fake the code, the server has to find a key that gives exactly the one the other person already has (about 2^80 tries) while they wait. This needs handshake messages without extra data, so their exact size is checked.
- **Messages:** each packet has its own nonce, which always goes up, and travels inside `message`. Only one text travels at a time. It is sent again every 3 seconds, as a new packet, until the other side confirms it, so nothing is lost or repeated when the network drops.
- **Closing:** encrypted once there are keys. Otherwise the server could fake it to make both people start over, hoping they do not compare the code again.
- **Several devices:** the invitation shows up on all of them and the first one to accept keeps the conversation. The others find out when they get a packet they cannot decrypt.
- **Both invite at the same time:** the invitation of the first alias in alphabetical order stands, and the other client accepts it by itself.

If one of the clients is killed, the other one is not told: its messages stay as not confirmed.

### Deployment

- **Server:** a container (`docker-compose.yml`) with the image of a release, `ghcr.io/nellsavedra/httchat`. The database is in its `data` volume, and the settings and the Resend key are in the environment. `bun run deploy` sets the release in the environment of the Dokploy service and redeploys it.
- **Releases:** each version tag makes one in GitHub Actions: the client for macOS, Linux and Windows with GoReleaser, and the image of the server for amd64 and arm64. Homebrew installs the client from the tap `nellsavedra/homebrew-tap`, as a cask. The binary is not signed by Apple, so the cask removes the quarantine mark that macOS puts on downloads. The workflow writes to the tap with a deploy key that only has access to that repository.
- **HTTPS:** a reverse proxy receives the connections. If it can ask for a login of its own, that has to be off for this address: the client could not get through it, and httchat has its own.
- **Address of each client:** the proxy goes straight to port 4488 of the container. A second one in between would hide who is connecting, and everyone would share the same limits.
- **What the proxy can see:** HTTPS ends there, so whoever controls it could read the channels, like the server admin. Private conversations are still encrypted.
- **Backups:** SQLite recovers by itself from a copy of the whole volume at one instant, such as a snapshot, even if it was taken while running.

### Choosing a server

The client has no server built in. The first time, it asks for the address; after that, it uses the last one, which is kept in a file for each `--profile`. `/connect <server>` goes to another one from the chat, and Esc does it before logging in. `--server` is only for that run.

- **Check:** before leaving the current server, and every time it starts, the client asks `GET /v1/server`, which needs no session. It has to answer `{"name":"httchat","api":1}`.
- **`api`** is the version of the API. It goes up only when older clients stop working, and the client refuses any version but its own, saying which of the two is older. That route has to stay the same in every version.
- **If it fails:** from the chat, the user stays where they are. When starting, a server that is down is tried again, and one that is not httchat or has another version takes the user back to typing the address. The saved session is kept in both cases.
- **Changing:** private conversations are closed first, like when quitting. The session on the previous server stays in the keychain, so going back needs no code.

### Windows of the TUI

One per channel or private conversation. The text being typed belongs to its window, and no window is changed or closed by itself while there is something typed: otherwise something private could end up in a channel.

### IRC habits

The user asked for the TUI to feel like an IRC client (2026-12-13). All of it lives in the client, so the API does not change:

- **Actions:** `/me <text>` sends a message that starts with `/me `, and the client shows it as `* alias text`. Other clients show the text as it is.
- **Mentions:** a message with the user's alias as a whole word, with or without `@`, stands out. An accented letter next to the alias makes it part of another word, so `ana` is not named in `mañana`. The count of that window turns red, the terminal title says how many messages are waiting for the user, and the terminal rings if the user is not looking at that window. Private messages count the same way.
- **Tab:** completes a command at the start of the line, a channel after `#`, or an alias, starting with whoever wrote last. With nothing to complete, it changes window as before.
- **Keys:** Alt+1…9 goes to a window by its place. Ctrl+P and Ctrl+N bring back what was sent from the window on screen. It is kept only in memory and only for that window, so something said in private cannot come back in a channel.
- **Names:** `/list`, `/names`, `/part`, `/query` and `/j` work as `/channels`, `/who`, `/leave`, `/msg` and `/join`. `/clear` empties a window on screen; the messages stay on the server.

### Two sessions on the same Mac

The client has a `--profile <name>` option, so that two terminals can log in with different accounts without sharing the keychain token.

## Open

- Whether sessions expire after some time without use. Right now they last until someone closes them.
- How long channel messages are kept.

## Build order

Approximate times if Claude writes the code.

1. **Login, one channel and a basic TUI** (1-2 hours). Done when: two terminals log in with two different emails and talk to each other in `#general`, with the code showing up in the server console.
2. **Public channels, private channels and conversations** (1-2 hours). Done when: one test proves that a non-member cannot read a private channel by any route, and another that a conversation leaves no trace in the database.
3. **Moderation, invitations and unread messages** (1-2 hours). Letting people in was done after step 2, at the user's request.
4. **Deployment** (1 hour, plus waiting for DNS). Includes HTTPS, backups and setting up the domain to send emails. Sending them with Resend was done after step 2, at the user's request.
