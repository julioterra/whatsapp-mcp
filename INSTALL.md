# Installing on a new Mac

A step-by-step walkthrough for setting this project up on a fresh macOS machine, from an empty Terminal to Claude Desktop reading your WhatsApp messages.

It assumes an **Apple Silicon** Mac (M1 or later). Everything except voice-message transcription also works on Intel.

There are two ways to finish, and you choose at step 7:

- **Moving from another Mac** — you copy your existing accounts across. No QR code, no history re-download, nothing lost.
- **Starting fresh** — you link each phone by scanning a QR code.

If you already run this on another Mac, use the first. Re-linking discards your complete local history and replaces it with whatever the phone chooses to resend, which is always less.

---

## 1. Install the Xcode Command Line Tools

These provide `git` and the C compiler. The bridge needs the compiler because its SQLite driver is written in C.

```bash
xcode-select --install
```

A dialog appears; click **Install** and wait for it to finish. If it says the tools are already installed, move on.

There is no separate git install: it comes with these tools. Check:

```bash
git --version
```

If that prints a version number, you're set.

## 2. Install Homebrew

[Homebrew](https://brew.sh) installs the rest.

```bash
/bin/bash -c "$(curl -fsSL https://raw.githubusercontent.com/Homebrew/install/HEAD/install.sh)"
```

At the end it prints a **"Next steps"** section with two or three commands that add `brew` to your PATH. Run them — on Apple Silicon they look like this:

```bash
echo 'eval "$(/opt/homebrew/bin/brew shellenv)"' >> ~/.zprofile
eval "$(/opt/homebrew/bin/brew shellenv)"
```

Check:

```bash
brew --version
```

## 3. Install Go and ffmpeg

```bash
brew install go ffmpeg
```

- **Go** runs the bridge. This project needs Go 1.26 or newer; Homebrew installs the latest.
- **ffmpeg** is required for transcribing voice messages, which arrive as Opus audio.

Check:

```bash
go version        # go1.26 or later
ffmpeg -version | head -1
```

## 4. Install uv

[uv](https://docs.astral.sh/uv/) runs the Python half. It also downloads a suitable Python by itself, so you don't need to install Python separately.

```bash
curl -LsSf https://astral.sh/uv/install.sh | sh
```

Open a **new** Terminal window so the PATH change takes effect, then check:

```bash
uv --version
which uv          # note this path — you need it in step 9
```

It is usually `/Users/<you>/.local/bin/uv`.

## 5. Install Claude Desktop

Download it from [claude.ai/download](https://claude.ai/download), drag it to Applications, open it once and sign in. That creates the settings folder used in step 9.

## 6. Get the code

Keep the project somewhere that is **not** synced — not in iCloud Drive, Desktop or Documents if those are synced to iCloud, and not in Dropbox. It holds your full message history, and sync services also corrupt SQLite databases while they're being written.

```bash
mkdir -p ~/Developer
cd ~/Developer
git clone https://github.com/julioterra/whatsapp-mcp.git
cd whatsapp-mcp
git remote add upstream https://github.com/lharries/whatsapp-mcp
```

Download the dependencies and confirm everything builds:

```bash
cd whatsapp-bridge
go build -o /dev/null .
cd ../whatsapp-mcp-server
uv sync
cd ..
```

`go build` printing nothing means success. If it complains about `CGO_ENABLED`, step 1 didn't finish.

Confirm the server is still read-only:

```bash
grep -n -B3 "^def send_" whatsapp-mcp-server/main.py
```

Every `send_*` function must have a **commented-out** `# @mcp.tool()` above it. If any line shows a live `@mcp.tool()`, stop — something is wrong with the checkout.

## 7. Bring your accounts over — or create them

### 7a. Moving from another Mac

Three things live only on the old machine, because they're personal and never committed:

| What | Where, inside `whatsapp-bridge/` |
|---|---|
| Your accounts file | `instances.conf` |
| Each account's store | `store-<name>/` — e.g. `store-US/`, `store-Brasil/` |
| The original single-account store, if you still use it | `store/` |

Each `store-<name>/` folder contains the linked-device identity. Copying it means the new Mac **is** the same linked device: WhatsApp sees no change, and nothing needs scanning.

**The one rule: never run the same account on both Macs at once.** One session driven from two places corrupts it.

**On the old Mac:**

1. Stop every bridge — press Ctrl+C in each bridge Terminal window. Check none are left running:

   ```bash
   pgrep -fl "main.go|whatsapp-client"
   ```

   Nothing printed means they're all stopped.

2. Quit Claude Desktop (⌘Q).

3. Bundle the personal files into one archive:

   ```bash
   cd ~/Developer/whatsapp-mcp/whatsapp-bridge
   tar czf ~/whatsapp-stores.tgz instances.conf store-*/ store/
   ```

   (Drop `store/` from that line if you don't have one.)

4. Move `~/whatsapp-stores.tgz` to the new Mac with **AirDrop** or a USB drive. It contains your entire message history, so don't send it through email, chat or a cloud folder.

**On the new Mac:**

```bash
cd ~/Developer/whatsapp-mcp/whatsapp-bridge
tar xzf ~/Downloads/whatsapp-stores.tgz
rm ~/Downloads/whatsapp-stores.tgz
```

Then open `instances.conf` and check the `media_dir` line. It is a full path from the old Mac, and if your username or folders differ it needs updating:

```bash
open -e instances.conf
```

**Don't start the bridges on the old Mac again.** Once you've confirmed the new one works (step 10), delete the old copy of the store folders and the archive.

Skip to step 8.

### 7b. Starting fresh

Create your accounts file from the example and edit it:

```bash
cd ~/Developer/whatsapp-mcp/whatsapp-bridge
cp instances.conf.example instances.conf
open -e instances.conf
```

One line per account — `name, port, number, "description"`. The [README](README.md#1-create-the-accounts-file) explains each field. Set `media_dir` to where you want downloaded photos and documents saved; `~/Claude/whatsapp` is a good default.

## 8. Start the bridges

Each account needs its own Terminal window, left open. Always start from inside `whatsapp-bridge/` — the bridge finds its store by relative path, and starting it anywhere else silently creates a new empty one.

```bash
cd ~/Developer/whatsapp-mcp/whatsapp-bridge
go run main.go US
```

Use your own account names in place of `US`. The first run takes a minute to compile.

It prints which account, port and download folder it's using:

```
Instance: US   store: store-US   port: 8080
Downloads: /Users/you/Claude/whatsapp/US
```

- **If you moved your stores (7a):** it should reach `✓ Connected to WhatsApp!` without showing a QR code. If a QR code appears, the store wasn't copied into the right place — press Ctrl+C and check the folder name matches the account name exactly, including capitals.
- **If you're starting fresh (7b):** a QR code appears. On the phone for *that* account, open WhatsApp → Settings → Linked Devices → Link a Device, and scan it within 3 minutes. The first sync can take fifteen minutes or more.

Repeat in a new Terminal window for each other account.

Check a bridge is answering (use that account's port):

```bash
curl -s -o /dev/null -w '%{http_code}\n' -X POST http://127.0.0.1:8080/api/download
```

`400` means it's up.

## 9. Connect Claude Desktop

Open its settings file:

```bash
open -e ~/Library/Application\ Support/Claude/claude_desktop_config.json
```

If the file doesn't exist yet, create it with the content below. If it does exist and already lists other MCP servers, **add** these entries inside the existing `"mcpServers"` — don't replace the file.

Add one entry per account. Only the name and `WHATSAPP_INSTANCE_NAME` change between them:

```json
{
  "mcpServers": {
    "whatsapp-US": {
      "command": "/Users/<you>/.local/bin/uv",
      "args": ["--directory", "/Users/<you>/Developer/whatsapp-mcp/whatsapp-mcp-server", "run", "main.py"],
      "env": { "WHATSAPP_INSTANCE_NAME": "US" }
    },
    "whatsapp-Brasil": {
      "command": "/Users/<you>/.local/bin/uv",
      "args": ["--directory", "/Users/<you>/Developer/whatsapp-mcp/whatsapp-mcp-server", "run", "main.py"],
      "env": { "WHATSAPP_INSTANCE_NAME": "Brasil" }
    }
  }
}
```

Replace `/Users/<you>/.local/bin/uv` with the output of `which uv` from step 4 — it must be the full path, because Claude Desktop doesn't see your Terminal's PATH. Replace the project path with where you cloned it.

Check the file is valid JSON before going on:

```bash
python3 -m json.tool ~/Library/Application\ Support/Claude/claude_desktop_config.json > /dev/null && echo ok
```

## 10. Restart Claude Desktop and test

Quit Claude Desktop with **⌘Q** (closing the window isn't enough) and reopen it.

Ask it:

- *"Which WhatsApp accounts can you see?"* — it should name each account and its phone number.
- *"What are my most recent WhatsApp chats?"* — the dates should be current.

The first time you ask Claude to transcribe a voice message it downloads the speech model, about 1.6 GB, so that one request takes a few minutes. Later ones are fast.

### Optional: run the test suites

```bash
cd ~/Developer/whatsapp-mcp/whatsapp-bridge && go test ./...
cd ~/Developer/whatsapp-mcp && uv run --directory whatsapp-mcp-server python test_config.py
uv run --directory whatsapp-mcp-server python test_transcription.py
```

The transcription test also triggers the 1.6 GB model download if it hasn't happened yet.

## 11. Keep the bridges running (recommended)

Up to here, the bridges only run while their Terminal windows stay open. Close the window, log out, or restart the Mac, and new messages stop arriving. This step turns each bridge into a background service: macOS starts it when you log in, and restarts it if it ever stops.

Only the bridges need this. Claude Desktop starts the MCP server itself whenever it opens.

**Every account must be linked first.** The Terminal run in step 8 does that: it shows the QR code and creates `store-<name>/`. A background service has nowhere to show a QR code, so the script refuses to install any account that isn't linked yet. Your existing stores are used exactly as they are — nothing is re-linked, and no history is lost.

**1. Stop the Terminal bridges.** Press Ctrl+C in each bridge window. An account must never run twice at once. The script checks for this, and so does the bridge itself.

**2. Install:**

```bash
cd ~/Developer/whatsapp-mcp/whatsapp-bridge
./always-on.sh install
```

This builds the bridge into `~/.local/bin/whatsapp-bridge`, creates one launch agent per account in `instances.conf` (`~/Library/LaunchAgents/local.whatsapp-bridge.<name>.plist`), and starts each agent. You should see:

```
US: starting... up on 127.0.0.1:8080
Brasil: starting... up on 127.0.0.1:8081
```

To install only some accounts, name them: `./always-on.sh install US`.

macOS may show a notification that a background item was added. Leave it allowed under **System Settings → General → Login Items**. If you switch it off there, the bridges stop starting at login.

**3. Check it:**

```bash
./always-on.sh status
```

```
US: running, pid 4242, last exit 0; answering on 127.0.0.1:8080
Brasil: running, pid 4243, last exit 0; answering on 127.0.0.1:8081
```

For a full test, restart the Mac, log in, don't open Terminal, and ask Claude for your most recent chats.

### Living with it

| To… | Run (from `whatsapp-bridge/`) |
|---|---|
| See whether each bridge is up | `./always-on.sh status` |
| Pick up new code after `git pull` | `./always-on.sh restart` — this rebuilds; the service runs the built copy, not the source |
| Turn the services off and remove them | `./always-on.sh stop` |

To see why a bridge isn't answering, read the end of its log without scrolling through your messages:

```bash
grep -h -i -E "connected|error|warn|in use|needs attention" store-US/logs/*.log | tail
```

**Re-linking (about every 20 days).** When WhatsApp expires a link, the service can't show you a QR code, so it doesn't try. It writes one line to its log and stops, and stays stopped until you re-link. It doesn't keep retrying. You'll notice because Claude's results stop at the date the link expired, and `./always-on.sh status` says why:

```
US: not running, last exit 0; STOPPED. NEEDS ATTENTION: "US" was logged out by the phone, or its link expired. ...
```

Your messages, transcripts and downloads are untouched; only the link is gone. To re-link that account:

```bash
./always-on.sh stop US
go run main.go US          # scan the QR code with that phone, wait for "✓ Connected", then Ctrl+C
./always-on.sh install US
```

**Logs: one file per day, deleted after 30 days.** Each bridge writes to `store-<name>/logs/bridge-YYYY-MM-DD.log`, starting a new file at midnight. Files older than 30 days are deleted automatically — on startup and at each new day — so there is nothing to clean up by hand and no cleanup job to schedule. Days the Mac was off simply have no file, and if it was off for weeks, the backlog is deleted the moment the bridge starts again. The one exception: after `./always-on.sh stop`, no bridge is running to clean up, so that account's logs stay until you start it again or delete `store-<name>/logs/` yourself (the script reminds you).

To keep logs for a different number of days, reinstall with the setting:

```bash
WHATSAPP_LOG_DAYS=7 ./always-on.sh install
```

A busy account writes tens of kilobytes a day (about one 150-byte line per message), plus a one-time burst during history sync right after linking. `logs/launchd.log` only catches anything printed before the bridge opens the day's log, such as a crash at startup, and normally stays empty.

**The log files contain your messages.** Each bridge prints the text of every message it receives. The `logs/` folder is inside the private store and only your user can open it. Never paste a log anywhere; to check on a bridge, use the `grep` above rather than reading the whole file.

**A Mac that stays on (e.g. a Mac mini).** Running for weeks without a restart is the normal case: each bridge starts a new log at midnight and deletes old ones on its own, with no restart needed. Three things are worth setting:

- **System Settings → Energy:** turn on *Prevent automatic sleeping when the display is off* and *Wake for network access*, so the Mac stays connected.
- **Same pane:** turn on *Start up automatically after a power failure*.
- **The bridges start at login, not at power-on.** Launch agents run when your user logs in. After a power cut or an update restart, nothing runs until someone logs in. *Automatic login* (System Settings → Users & Groups) avoids that, but macOS only offers it with FileVault off. FileVault encrypts the disk, and this disk holds your full message history, so leaving FileVault on and logging in after a restart is the safer trade. `./always-on.sh status` after a restart tells you whether the bridges came back.

**Laptops.** A closed lid is fine. macOS wakes about every 15 minutes to keep the connection alive, and messages sent in between arrive on the next wake. The bridges only accept connections from the Mac itself, so being on public Wi-Fi exposes nothing.

---

## If something goes wrong

| What you see | Fix |
|---|---|
| `xcrun: error: invalid active developer path` | Command Line Tools missing — redo step 1 |
| `brew: command not found` | Run the "Next steps" commands from step 2, then open a new Terminal |
| `uv: command not found` | Open a new Terminal window after step 4 |
| Build error mentioning `CGO_ENABLED` or `gcc` | Command Line Tools missing — redo step 1 |
| A QR code appears after moving your stores | The `store-<name>` folder isn't next to `main.go`, or its name doesn't exactly match the account name |
| No WhatsApp tools in Claude | Wrong `uv` path or project path in the config, invalid JSON, or Claude wasn't fully quit with ⌘Q |
| Tools work but no new messages arrive | The bridge isn't running, or was started from outside `whatsapp-bridge/` |
| `port 8080 is already in use` | Another bridge for that account is running — a leftover Terminal window, or the background service from step 11 (`./always-on.sh status`) |
| `always-on.sh` says an account is not linked | Run it once in Terminal (step 8) and scan the QR code first |
| `./always-on.sh status` says `NOT answering` | Check its log (step 11). Most often the link expired — re-link it |
| Transcription fails every time | `ffmpeg` missing — redo step 3 |
| Claude can see send tools | Stop. The read-only protection is broken; see step 6 |

More in the [README's troubleshooting section](README.md#troubleshooting).

## Day-to-day

- The bridges must stay running to receive new messages. Reading older messages still works without them, but downloading media and transcription don't. Step 11 keeps them running for you.
- About every 20 days WhatsApp expires each link. A bridge in Terminal shows a new QR code — scan it with that account's phone. A background service can't, so re-link it as described in step 11.
- After a `git pull`, run `./always-on.sh restart` so the services run the new code.
