# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## What this is

A fork of [lharries/whatsapp-mcp](https://github.com/lharries/whatsapp-mcp) that gives Claude **read-only** access to a personal WhatsApp account. Two processes:

- `whatsapp-bridge/` — Go. Connects to WhatsApp via the multi-device protocol (whatsmeow), mirrors messages into SQLite, and serves a small REST API on `127.0.0.1:8080` (this Mac only). Must be running for anything to work.
- `whatsapp-mcp-server/` — Python MCP server (FastMCP, stdio transport). Exposes the database to Claude Desktop as tools.

The fork exists to run **one instance per WhatsApp account** rather than one install total. See "Running multiple accounts" below.

## Critical invariant: this install is READ-ONLY

The send tools are **deliberately disabled**. In `whatsapp-mcp-server/main.py`, the `@mcp.tool()` decorator is commented out above:

- `send_message`
- `send_file`
- `send_audio_message`

**Do not re-enable these.** Do not add new tools that send, reply, react, or otherwise write to WhatsApp. If a task seems to need sending, say so and stop — the repo owner will decide.

### Why

This server reads group chats containing people outside the account owner's control. Every message is untrusted input that reaches a model's context. Combining that with the ability to send messages from the owner's real number creates a working prompt-injection path: a crafted message could induce Claude to reply, forward, or leak conversation contents. Removing the send tools breaks the chain structurally rather than relying on anyone remembering to be careful.

This is a deliberate security decision, not an oversight or an incomplete install.

The underlying plumbing is still live: `whatsapp.py` keeps working `send_*` functions, and the bridge still serves `POST /api/send`. Only the MCP tool surface is closed. That is intentional — but it means restoring send capability is a one-character edit, which is why the check below matters.

### Verify it still holds

```bash
grep -n -B3 "^def send_" whatsapp-mcp-server/main.py
```

Every `send_*` function should have a **commented-out** decorator above it. If any shows a live `@mcp.tool()`, the invariant is broken — flag it immediately.

## Relationship to upstream

`origin` is this fork; `upstream` is `lharries/whatsapp-mcp`. Two commits diverge from upstream and both must survive any merge:

1. **The send-tool disabling** described above.
2. **A whatsmeow upgrade.** `go.mod`/`go.sum` are bumped well past upstream's pin, and `main.go` is adapted to the newer API, which threads `context.Context` through `client.Download`, `sqlstore.New`, `container.GetFirstDevice`, `client.GetGroupInfo`, and `Store.Contacts.GetContact`.

Merging upstream can revert either one. After any `git merge upstream/main`:

1. Re-run the grep above. If upstream's `main.py` won the merge, the decorators are live again.
2. Rebuild the bridge. Upstream's `main.go` will not compile against this whatsmeow (missing ctx arguments), and upstream's `go.mod` will not compile against this `main.go`. The two halves travel together.

## Architecture

Reads and writes take different paths, which is why a stale-looking bug is usually a bridge problem, not an MCP problem:

- **Reads** (`list_messages`, `list_chats`, `search_contacts`, `get_message_context`, …) never touch the bridge. `whatsapp.py` opens `whatsapp-bridge/store/messages.db` directly with `sqlite3`. They still return data when the bridge is down — just increasingly stale data.
- **`download_media`** and the disabled `send_*` functions POST to `http://127.0.0.1:8080/api/{download,send}` on the bridge. These are the only calls that need the Go process alive.

The bridge writes to SQLite from two sources: live `events.Message` (`handleMessage`) and WhatsApp's bulk `events.HistorySync` (`handleHistorySync`), which arrives in bursts after pairing. Both funnel into `storeMessageEvent`, and that is load-bearing — the two paths drifted apart once and it cost 151 messages.

### Rules for the message handlers

**History sync messages must go through `client.ParseWebMessage`.** whatsmeow only calls `UnwrapRaw` on live events, so a history message read straight off its `WebMessageInfo` is still wrapped — `deviceSent`, `ephemeral`, `viewOnce`, `documentWithCaption`, and edits. An edit in particular arrives as a bare `protocolMessage` holding the new body under the *original* message's ID; extracting fields directly finds no text and drops it. `ParseWebMessage` unwraps all of that and re-files the edit onto the message it edits.

**Write the chat row before its messages.** `messages` holds a foreign key to `chats(jid)`, so on a fresh store every message inserted before its chat is rejected outright. `storeConversation` does both in order; do not separate them.

**`last_message_time` only moves forward.** `StoreChat` upserts with a comparison rather than `INSERT OR REPLACE`, because history sync and on-demand backfill deliver batches of old messages that would otherwise drag a chat backwards in `list_chats`.

**Say what you skip.** The `content == "" && mediaType == ""` guard is the last stop before a message disappears, and it logs the protobuf field name. A silent drop is indistinguishable from a message that never arrived, and telling those apart afterwards is expensive. Expect `couldn't find sender` warnings on group system entries — those carry no content and were always dropped; the warning is the logging working, not a fault.

### Detecting gaps

whatsmeow writes a row into `whatsmeow_message_secrets` for every message it receives — live *and* from history sync — before the bridge's handler runs. Anti-joining it against `messages.db` separates messages the bridge dropped from messages WhatsApp never sent:

```bash
sqlite3 store-US/messages.db "
attach 'store-US/whatsapp.db' as w;
select (select count(*) from w.whatsmeow_message_secrets) received,
       (select count(*) from messages) stored,
       (select count(*) from w.whatsmeow_message_secrets s
          where not exists (select 1 from messages m where m.id = s.message_id)) dropped;"
```

`dropped` should only grow by reactions and protocol messages, which carry nothing to store. It cannot see server-side omissions — nothing local can, by definition.

**History sync is not a source of truth and never becomes one.** It is generated by the phone, best-effort, and a measured sync omitted ~3% of a month. Never re-link to migrate hosts: copy the whole `store-<name>/` directory, which preserves the device identity so the new host is the same linked device. Never run two copies of one session at once.

### Data model

`store/messages.db` has exactly two tables, created in `NewMessageStore`: `chats(jid, name, last_message_time)` and `messages(id, chat_jid, sender, content, timestamp, is_from_me, media_type, filename, url, media_key, file_sha256, file_enc_sha256, file_length)`, keyed on `(id, chat_jid)`.

Consequences worth knowing before writing a query:

- **There is no contacts table.** `search_contacts` derives contacts from `chats` rows whose JID is not `%@g.us`, so a person with no direct chat is not findable, and display names come from whatever `GetChatName` resolved at sync time.
- **Media is metadata-only at rest.** The message row stores the URL and decryption keys; bytes are fetched on demand by `download_media` and written to `whatsapp-bridge/store/<chat_jid>/<filename>`.
- **Group senders** are bare JIDs in `messages.sender`; `get_sender_name` resolves them back through `chats`.
- `store/whatsapp.db` is separate and belongs to whatsmeow — device identity and Signal session state. Do not query or migrate it.
- `store/transcriptions.db` is a **sidecar** written by the MCP server, not the bridge. It is deliberately not a table inside `messages.db`, because the message store is disposable — resetting a broken sync deletes it — and transcription is the expensive part to redo.

### Working directory matters

The bridge opens `store/...` by **relative** path. Run it from inside `whatsapp-bridge/` or it will silently create a second, empty database elsewhere. The MCP server resolves the same file by absolute path relative to its own source file, so a bridge started from the wrong directory shows up as "tools work, but no new messages ever arrive."

## Voice message transcription

`transcribe_audio(message_id, chat_jid)` turns a voice note into text. It downloads the audio if needed, transcribes it, and caches the result.

Transcription runs **locally**, on this machine, via `mlx-whisper` on the GPU. Voice notes are personal messages; sending them to a hosted API would contradict the rule the rest of this install is built around. That constraint drove the engine choice, but it cost nothing — measured on real voice notes, MLX beat CPU `faster-whisper` on both axes:

| Engine | Speed | Peak RSS |
|---|---|---|
| `faster-whisper`, large-v3-turbo, int8 CPU | 2.5x realtime | 2.03 GB |
| **`mlx-whisper`, large-v3-turbo, GPU** | **24x realtime** | **1.72 GB** |

Notes for anyone changing this:

- **Do not drop to a smaller model to save memory.** `small` runs faster but mis-hears proper names and produces plausible-looking wrong sentences, which is worse than a slow transcript — a wrong name in a household or contractor message is actively misleading.
- The model is loaded lazily on first use and cached by `mlx_whisper` for the process lifetime, so an idle server costs nothing. First use downloads ~1.6GB.
- `mlx-whisper` is Apple-Silicon-only, declared in `pyproject.toml` with a platform marker so the rest of the server still installs elsewhere.
- The cache is keyed on the model, so changing `WHATSAPP_WHISPER_MODEL` re-transcribes rather than silently serving output from the previous one.

`WHATSAPP_WHISPER_MODEL` and `WHATSAPP_TRANSCRIPTS_DB` are listed with the other settings under [Running multiple accounts](#settings).

## Running multiple accounts

One checkout serves several accounts. An account is a bridge plus an MCP server sharing a name, a port and a store directory.

**The configuration surface is `whatsapp-bridge/instances.conf`, not environment variables.** Env vars still work and take precedence, but they are the override, not the interface — the file is what a user edits. It is gitignored (it holds phone numbers); `instances.conf.example` is the committed template.

```
# name, port, number, "description"
personal, 8080, 15551234567, "Personal US number, family and friends"
work,     8081, -,           "Work number, colleagues and clients"
```

Comma-separated, description quoted so its own commas survive. Parsing is deliberately forgiving: quotes optional, spacing ignored, and the number is only taken as a number if it has at least `minPhoneDigits` digits — otherwise `personal, 8080, "My US number"` would silently turn the description into a phone number and then refuse to connect. Empty or `-` skips the check. From `whatsapp-bridge/`:

```bash
go run main.go personal      # name selects the entry
```

`store-<name>` and the port are derived, so the only thing typed is the name. An unknown name errors and lists the names that do exist. The MCP server needs one variable, `WHATSAPP_INSTANCE_NAME`, and reads the same file for everything else.

### Downloaded media

Attachments default to `<store>/<chat_jid>/`, which keeps personal files inside the repo — gitignored, but also invisible to anything that isn't this program. `media_dir` in `instances.conf`, or `WHATSAPP_MEDIA_DIR`, moves them; `~/Claude/whatsapp` is the useful answer since that is Claude Desktop's own files folder.

When set, the path is `<media_dir>/<instance>/<chat_jid>/`. The account level is not decoration: a direct chat is named after the *other* party, so the same JID appears on every account, and two accounts sharing a media directory would otherwise overwrite each other's copy of `Document.pdf` from the same sender. Keep it if you touch `mediaPath`.

The file is saved as `<message id>_<name>`. The name on the message row is not unique and never was: image, video and audio names are generated from the send time at one-second resolution, and a document arrives with whatever name the sender typed, so one chat holds many messages all claiming to be `image_20260901_135344.jpg` and any two people can send `Contract.pdf`. History sync makes this the normal case rather than an edge case — it writes months of attachments at once.

The consequence was worse than a lost file. `downloadMedia` treats an existing file as already downloaded and returns it without fetching, so asking for the second image handed back the *first* image's bytes under the second message's ID: the wrong picture, silently, with nothing in the logs. The message ID is half the primary key of `messages`, so prefixing it makes the name unique inside the chat directory while leaving the sender's own filename readable. `mediaFileName` also reduces that filename to a single path element, because `../../../x` is a legal thing for a sender to name a document.

Path handling, all covered by tests: full paths, spaces and commas inside folder names, and optional surrounding quotes. `~/` is expanded in Go, because a value from `instances.conf` or a JSON config never passes through a shell and would otherwise create a directory literally named `~`. `~otheruser` is deliberately *not* imitated — `checkMediaDir` rejects it at startup rather than half-supporting shell syntax.

Transcription follows the media directory automatically: `transcribe_audio` uses the absolute path the bridge returns from `/api/download` and never reconstructs one, so the Python side has no knowledge of the layout. Keep it that way. The transcript cache is keyed on `(message_id, chat_jid, model)` rather than the path, so moving `media_dir` does not invalidate existing transcripts. There is a test covering transcription from a path containing spaces and commas, since `mlx_whisper` shells out to ffmpeg.

`settingLine` distinguishes `key = value` from an account by looking for a comma *before* the `=`, not anywhere in the line, so a folder name containing a comma does not silently turn the setting into a malformed account entry. `loadInstance` skips settings lines so they never appear in the "no account named" suggestion list.

### The label must not be able to lie

Which account a bridge serves is decided by **whichever phone scans the QR code**. The name is only a label, so nothing structurally prevented scanning the Brazilian phone into `store-us` and having Claude confidently report Brazilian messages as US ones.

`confirmAccount` closes that: after login it reads `client.Store.ID.User` — the real linked number — prints it, and if `instances.conf` names a different number, exits before syncing anything. It then writes `instance.json` into the store, which `config.linked_account()` reads so the model is told the verified number rather than the label alone.

If you touch this area, keep that property: a label that can silently disagree with reality is worse than no label, because it is trusted.

### What the model is told

The name becomes the MCP server name (`whatsapp-personal`), and `server_instructions()` states the account name, its description, and the verified phone number. It also carries two warnings that exist because they are easy to get wrong:

- Other WhatsApp servers may be connected, holding entirely separate data.
- **The same person can appear on more than one account** — a colleague who is also a friend, someone who has both numbers. A conversation may be split across accounts, so one account can show only half of it. The model is told to check the others before concluding something is absent or complete, and to attribute what it reports to an account.

### Settings

Relative `WHATSAPP_STORE_DIR` resolves against `whatsapp-bridge/` in both processes, so one value configures the pair.

| Variable | Default |
|---|---|
| `WHATSAPP_INSTANCE_NAME` | `whatsapp` |
| `WHATSAPP_STORE_DIR` | `store`, or `store-<name>` when named |
| `WHATSAPP_BRIDGE_PORT` | `8080`, or the conf file's port |
| `WHATSAPP_ACCOUNT_NUMBER` | the conf file's number |
| `WHATSAPP_BRIDGE_URL` | `http://127.0.0.1:<port>` |
| `WHATSAPP_INSTANCE_DESCRIPTION` | the conf file's description |
| `WHATSAPP_INSTANCES_FILE` | `instances.conf` |
| `WHATSAPP_MEDIA_DIR` | unset — attachments stay in `<store>/` |
| `WHATSAPP_MESSAGES_DB` | `<store>/messages.db` |
| `WHATSAPP_TRANSCRIPTS_DB` | `<store>/transcriptions.db` |
| `WHATSAPP_WHISPER_MODEL` | `mlx-community/whisper-large-v3-turbo` |
| `WHATSAPP_UNATTENDED` | unset — set by the launch agent: never show a QR code |
| `WHATSAPP_LOG_DIR` | unset — output stays on the terminal; set: daily log files there |
| `WHATSAPP_LOG_DAYS` | `30` |

Defaults reproduce the original single-account layout. A bad port falls back rather than refusing to start; an empty value counts as unset so a blank store dir cannot point at the filesystem root.

## Running always-on (launchd)

`whatsapp-bridge/always-on.sh` turns each linked account into a per-user launch agent, `~/Library/LaunchAgents/local.whatsapp-bridge.<name>.plist`, that starts at login and restarts on exit. User-facing steps are in INSTALL.md step 11. Only the bridges get agents: Claude Desktop spawns the MCP servers itself over stdio.

The agents run a **built binary** at `~/.local/bin/whatsapp-bridge`, not `go run`, so a code change does nothing until `./always-on.sh restart` rebuilds it. That is the first thing to check when a fix "didn't work" on an always-on machine.

Properties to keep if you touch this:

- **The bridge listens on `127.0.0.1` only** (`listenAddr`, with a test). It used to bind every interface, which put `/api/send` on any Wi-Fi network a laptop joined. The read-only invariant closes the *MCP* surface; this closes the network one. The MCP server's default `BRIDGE_URL` is `127.0.0.1`, not `localhost`, because `localhost` may resolve to `::1` first.
- **The port is claimed before WhatsApp is contacted** (`claimPort`). Before this, a bridge whose port was taken printed an error from a goroutine and kept its WhatsApp connection open — so a Terminal bridge plus its launch agent was two copies of one session, which the "never run two copies" rule forbids. Now the second one exits before connecting. Do not move `claimPort` after `client.Connect`.
- **Exit codes mean something, and the agent depends on them.** Exit 1 = transient (no network at boot, connect failure): launchd restarts it after `ThrottleInterval`. Exit 0 via `stopForPerson` = only a person can fix it (not linked, logged out / link expired, wrong phone, client outdated): the agent's `KeepAlive` is `SuccessfulExit: false`, so it stays stopped. A new failure path in `main` must pick one deliberately. A bare `return` exits 0 and silently means "never retry" — that was every failure's behaviour before, which would have left a bridge dead after booting offline.
- **Unattended bridges never show a QR code.** The agent sets `WHATSAPP_UNATTENDED=1`; an unlinked store then stops with one `NEEDS ATTENTION:` line instead of requesting codes from WhatsApp for three minutes, every restart. Linking always happens in Terminal (see Re-authentication). `always-on.sh status` reads that line back from the log.
- **A logout or a refused client version stops the bridge** (the `needsPerson` channel, fed by `needsPersonMessage`). Previously each left it up with the API answering, looking healthy while nothing could arrive. whatsmeow deletes the link concurrently with dispatching `LoggedOut`, so the handler only signals and `main` disconnects and exits.
- **`Client outdated (405)` means update whatsmeow.** whatsmeow hardcodes the WhatsApp Web version it claims to be, and WhatsApp periodically refuses old ones. It happened on 2026-12-07: both bridges stayed "running" all night receiving nothing. Fix: `go get go.mau.fi/whatsmeow@latest && go mod tidy`, build, test, `./always-on.sh restart`, on every machine. The link survives it; no re-scan. Expect to repeat this every few months.
- **The script refuses an account without `store-<name>/whatsapp.db`**, so a never-linked account is caught at install time rather than at login.
- **Logs contain message text** — `handleMessage` prints every body. Under the agent they go to `store-<name>/logs/bridge-YYYY-MM-DD.log` (dir 700, files 600, inside the gitignored store). Never point them at `/tmp`, `~/Library/Logs`, or anywhere shared, and quote them with `grep` for status lines, not `tail`.
- **The bridge rotates and prunes its own logs** (`logs.go`), because launchd can only append to one file forever and the alternatives — `newsyslog` (needs root) or copy-and-truncate from outside — either need privileges or lose lines. `WHATSAPP_LOG_DIR` turns it on; unset, output stays on the terminal. It replaces fds 1 and 2 with `dup2`, so whatsmeow's logger and runtime panics follow without any code knowing. It checks the date every minute instead of sleeping until midnight, because a long timer can fire late when a laptop sleeps through it. `pruneLogs` deletes by the date in the *name*, not mtime, and ignores files that don't match the pattern; there is a test for each. Retention is `WHATSAPP_LOG_DAYS`, default 30.
- **Status checks need a timeout.** Because the port is claimed before connecting, a bridge that is still connecting, or waiting on a QR scan in Terminal, holds the port but serves nothing, and a request to it hangs rather than failing.

When a link expires, the bridge stops and stays stopped until re-linked (it tries once more at each login). Re-link with `./always-on.sh stop <name>`, `go run main.go <name>` in Terminal, then `./always-on.sh install <name>`.

## Commands

There is no CI. Two test suites exist and both run in seconds:

```bash
cd whatsapp-bridge && go test ./...                                   # config + media direct-path handling
uv run --directory whatsapp-mcp-server python test_config.py          # per-instance configuration
uv run --directory whatsapp-mcp-server python test_transcription.py   # transcription + caching
```

The Python test synthesises its own speech with macOS `say` rather than checking in an audio fixture, because the only real audio here is personal messages.

**Start the bridge** (must stay running; blocks until Ctrl+C):

```bash
cd whatsapp-bridge && go run main.go
```

**Compile-check without running** — the fast way to validate a `main.go` or whatsmeow change:

```bash
cd whatsapp-bridge && go build -o /dev/null .
```

**Run the MCP server standalone** (it speaks stdio, so this only proves it imports and starts; Claude Desktop is the real driver):

```bash
cd whatsapp-mcp-server && uv run main.py
```

**Sync Python deps** after touching `pyproject.toml`:

```bash
cd whatsapp-mcp-server && uv sync
```

**Check the bridge is alive:**

```bash
curl -s -o /dev/null -w '%{http_code}\n' -X POST http://127.0.0.1:8080/api/download   # 400 = up
```

**Inspect the database** — counts and schema, not message text (see Data sensitivity):

```bash
sqlite3 whatsapp-bridge/store/messages.db '.schema' 'select count(*) from messages;'
```

`ffmpeg` is **required**: `mlx_whisper` shells out to it to decode Opus, so transcription fails without it. (`audio.py` also uses it, but that is part of the disabled send path.)

## Data sensitivity

`whatsapp-bridge/store/` holds a complete personal message history plus downloaded media. It is gitignored, and that must stay true.

- Never commit it. Never copy its contents into logs, issues, pastebins, or commit messages.
- Never move the repo into iCloud Drive, Dropbox, or any synced folder. Besides the privacy problem, concurrent sync corrupts SQLite mid-write.
- When debugging, quote the minimum necessary. Prefer row counts and schema over message text.

## Operating it

**Re-authentication:** the WhatsApp device link expires roughly every 20 days. The bridge prints a QR code to be scanned from the phone. This step is always human — never attempt to automate it. The QR wait times out after 3 minutes.

**Reset a broken sync:**

```bash
rm whatsapp-bridge/store/messages.db whatsapp-bridge/store/whatsapp.db
cd whatsapp-bridge && go run main.go   # then rescan
```

This discards local history and re-syncs from WhatsApp — and WhatsApp only replays a bounded window, so old messages may not come back. Confirm with the owner first.

Copy `messages.db` aside before doing it, always. Re-authenticating replaces a complete record with the phone's best-effort backfill, which can leave you with fewer messages than you started with. The copy is then the only way to fill those gaps back in, by inserting rows absent from the new store — dedupe on message id alone, never on `(id, chat_jid)`, because the `@lid` migration files the same message under different chat JIDs in different stores.

## Troubleshooting

| Symptom | Cause |
|---|---|
| No WhatsApp tools in Claude | Config path wrong, or Claude Desktop not fully quit (⌘Q) |
| Read tools work, `download_media` errors | Go bridge isn't running |
| All tools error | MCP server failed to start — run it standalone to see the traceback |
| Results stop at an old date | Bridge running from the wrong directory, or disconnected |
| Empty results after fresh auth | History sync still in progress — can take 15+ min |
| A message visible on the phone is absent | It only ever arrived via history sync, which is lossy. Check `whatsmeow_message_secrets` to tell "bridge dropped it" from "never sent" |
| `FOREIGN KEY constraint failed` on store | A message is being written before its chat row. See the handler rules above |
| Send tools visible | Invariant broken. Stop and flag. |
| Bridge exits `port … is already in use` | Another bridge holds the port — often the same account in both Terminal and its launch agent. `./always-on.sh status` |
| Code fix has no effect on an always-on machine | The agent runs the built binary. `./always-on.sh restart` |
| Sudden disconnect | Device unlinked, or the 4-device cap was hit |
| `NEEDS ATTENTION: … outdated client (405)` | WhatsApp refused whatsmeow's client version. Update whatsmeow and restart (see Running always-on) |
| `CGO_ENABLED=0` build error | `go-sqlite3` needs cgo; a C toolchain must be on PATH |
| Two attachments come back as the same file | Bridge is running a binary from before the media filename fix. Restart it, and delete the already-downloaded files that two messages claim |
| Every media download returns 403 | Bridge is running a binary from before the direct-path fix. Restart it. |
| Transcription fails on every file | `ffmpeg` missing, or not Apple Silicon (`mlx-whisper` will not have installed) |

## Editing the Claude Desktop config

`~/Library/Application Support/Claude/claude_desktop_config.json` usually contains **other MCP servers**. When touching it: back it up, edit in place, never regenerate the file wholesale, and diff before finishing. Losing the other entries is the standard failure here.
