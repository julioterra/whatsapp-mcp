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
curl -s -o /dev/null -w '%{http_code}\n' -X POST http://localhost:8080/api/download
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
| `address already in use` | Another bridge is already using that port — check for a leftover Terminal window |
| Transcription fails every time | `ffmpeg` missing — redo step 3 |
| Claude can see send tools | Stop. The read-only protection is broken; see step 6 |

More in the [README's troubleshooting section](README.md#troubleshooting).

## Day-to-day

- The bridges must stay running to receive new messages. Reading older messages still works without them, but downloading media and transcription don't.
- About every 20 days WhatsApp expires each link and that account's bridge shows a new QR code. Scan it with that account's phone.
