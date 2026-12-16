# WhatsApp MCP

Search your WhatsApp history, look up contacts, inspect attachments and send messages from an MCP client.
This fork of [lharries/whatsapp-mcp](https://github.com/lharries/whatsapp-mcp) uses
[whatsmeow](https://github.com/tulir/whatsmeow) as a linked device. It is not an official WhatsApp client.

The **Go bridge** maintains one linked device and a local SQLite index. The **Python MCP server** reads
the index in read-only mode and calls the bridge for live operations. Several MCP clients can share one
bridge. Local searches work while the bridge is offline, but the data may be stale.

> **Privacy:** Your MCP client can send tool results to its model provider. Treat messages, contact names,
> previews and files as untrusted input. Require approval for outgoing actions in your MCP client, or
> start with `WHATSAPP_READ_ONLY=true` in both processes. Do not share pairing codes, expose the bridge,
> or commit the store. The databases and downloaded media are not encrypted at rest.

## Install or upgrade

Install [Go 1.27 or newer](https://go.dev/dl/) and [uv](https://docs.astral.sh/uv/getting-started/installation/).
`uv` manages Python (3.14+). No GCC, MSYS2 or CGO setup is required, including on Windows.
Install [FFmpeg](https://ffmpeg.org/download.html) for voice conversion and visual previews
(`sudo apt install ffmpeg` on Ubuntu).

```sh
git clone https://github.com/DariuszPorowski/whatsapp-mcp.git
cd whatsapp-mcp
uv sync --locked --directory mcp-server
cd bridge
go run .
```

**Existing installation:** Stop the old bridge and back up the entire `bridge/store` directory
privately before starting this version. Keep both databases. Starting the new bridge migrates the message
schema, adds missing media columns, normalizes legacy times and builds the search index. Allow extra time
and disk space on the first start. Start the matching Python version after migration. Do not run the old
bridge against the upgraded store. To roll back, stop both processes and restore your backup.

1. On your phone select **WhatsApp > Linked devices > Link a device**. Scan the terminal QR or open
   `store/qr.png` locally while pairing. The bridge removes the PNG when pairing ends. Alternatively,
   start with `go run . -phone 15550100001` and choose **Link with phone number instead** on your phone.
2. Leave the bridge running. The phone supplies history asynchronously; full history is not guaranteed.
   On subsequent starts the bridge reuses the device. Stop with Ctrl+C.
3. Configure your MCP client below and restart it. Call `status` and `list_chats` to get started.

For a long-running installation, build once with `go build -o bridge .` (on Windows use
`go build -o bridge.exe .`). Run the binary from the bridge directory using your OS's
user service manager or Windows Task Scheduler, or set `WHATSAPP_STORE_DIR` to an absolute path.
Pair interactively first. Restart on transient failure, not in a tight loop after logout.

## Connect a client

For Claude Desktop or Cursor, merge this into the client's JSON configuration. Replace the example
paths with the actual absolute paths; use `command -v uv` on macOS/Linux or `(Get-Command uv).Source`
in PowerShell. Keep each path a single argument, including spaces.

```json
{
  "mcpServers": {
    "whatsapp": {
      "command": "/absolute/path/to/uv",
      "args": ["--directory", "/absolute/path/to/whatsapp-mcp/mcp-server", "run", "--locked", "main.py"],
      "env": { "WHATSAPP_READ_ONLY": "true" }
    }
  }
}
```

The example intentionally hides outgoing tools. Remove the `WHATSAPP_READ_ONLY` setting or set it
to `"false"` when you want to send. A read-only bridge still refuses writes from any client.

| Client | Configuration |
| --- | --- |
| Claude Desktop, macOS | `~/Library/Application Support/Claude/claude_desktop_config.json` |
| Claude Desktop, Windows | `%APPDATA%\Claude\claude_desktop_config.json` |
| Cursor | `~/.cursor/mcp.json` |
| VS Code | Use `servers` instead of `mcpServers` and `"type": "stdio"` in your MCP configuration. |
| OpenCode | Set `mcp.whatsapp` to `{"type":"local","command":["uv","--directory","/absolute/path/to/mcp-server","run","--locked","main.py"]}`. |

Windows example (escaped backslashes are required in JSON):

```json
{
  "mcpServers": {
    "whatsapp": {
      "command": "C:\\Users\\you\\.local\\bin\\uv.exe",
      "args": ["--directory", "C:\\src\\whatsapp-mcp\\mcp-server", "run", "--locked", "main.py"]
    }
  }
}
```

**Local Streamable HTTP:** For a compatible client such as a local Open WebUI installation, set
`WHATSAPP_MCP_TRANSPORT=streamable-http` and `WHATSAPP_MCP_TOKEN` to a private random ASCII value
of at least 32 characters in the server's environment. Run `uv run --locked main.py` in
`mcp-server`. Use `http://127.0.0.1:8000/mcp` with an `Authorization: Bearer <token>` header.
Use a different token from the bridge's. This does not publish a remote ChatGPT connector or provide
an OAuth login. Do not tunnel either service to the internet.

## Settings

Set shared options in **both** the bridge and MCP environments. They are separate processes; setting a
variable in a terminal does not configure a desktop app. Restart after changes.

| Environment variable | Default and effect |
| --- | --- |
| `WHATSAPP_STORE_DIR` | Bridge: `store` under its working directory. MCP: the repository's `bridge/store`. Use the same absolute directory. |
| `WHATSAPP_BRIDGE_PORT` | `8080`, loopback only. |
| `WHATSAPP_OUTBOX` | `outbox` inside the store. Only files from this directory can be uploaded. Never point it at your home directory or the store itself. |
| `WHATSAPP_READ_ONLY` | `false`. Set `true` to hide outbound MCP tools and refuse outbound bridge actions. Local downloads and history requests remain available. |
| `WHATSAPP_ALLOWED_CHATS` | Unset: all. Comma-separated exact international numbers or JIDs. MCP filters local queries; the bridge separately restricts live actions. This does not stop synchronization to disk. Group creation is disabled with an allowlist. |
| `WHATSAPP_ADMIN` | `false`. Set `true` on both sides for membership changes, blocking and direct chat deletion. Read-only mode takes precedence. |
| `WHATSAPP_MCP_TRANSPORT`, `WHATSAPP_MCP_PORT`, `WHATSAPP_MCP_TOKEN` | MCP only. Defaults to stdio. HTTP defaults to port `8000` and requires its own bearer token. |
| `WHATSAPP_WHISPER_MODEL` | Optional local faster-whisper model directory. See below. |

For multiple accounts, configure **one separate store, bridge port and named MCP entry per account**.
Never point two bridges at one store or reuse one account's message database for another phone.
Keep the store on a private local disk; on Windows, restrict access using your account's folder permissions.

## Tools

| Use | Tools |
| --- | --- |
| Check synchronization | `status`, `get_history_coverage`, `request_history` |
| Find people and chats | `search_contacts`, `list_chats`, `get_chat`, `get_direct_chat_by_contact`, `get_contact_chats`, `get_group_members`, `get_business_profile` |
| Read history | `list_messages`, `get_message_context`, `get_last_interaction` |
| Inspect attachments | `download_media`, `view_media`, `transcribe_audio` |
| Send and reply | `send_message`, `send_file`, `send_audio_message`, `forward_message`, `react_to_message`, `send_typing` |
| Manage messages | `edit_message`, `delete_message`, `mark_messages_read` |
| Groups, polls and events | `create_group`, `leave_group`, `send_poll`, `vote_poll`, `create_event` |
| Opt-in administration | `update_group_member`, `set_contact_blocked`, `delete_chat` |

**Search.** Use JIDs returned by the tools. Names are not unique. A hidden ID (`@lid`) is not a phone
number. Only WhatsApp-provided mappings link it to a phone JID. Results are structured JSON, not
formatted transcripts. Pages start at `0` and `limit` is `1..100`. Times are UTC; `before` and `after`
are exclusive ISO-8601 bounds. Dates without a zone are interpreted as UTC. Search is literal, including
`%`, `_` and quotes. Substrings of three or more characters use SQLite FTS5 trigram indexing when available.

`list_messages` returns newest matches first, with `id`, `chat_jid`, `sender_name`, `kind` and media
metadata. Surrounding messages are nested under `before` and `after`, not counted as search results.
Set `include_context=false` for a compact page. Context is limited to 50 per side and 500 per page.
Supply `chat_jid` to disambiguate repeated IDs. Use `unread_only=true` with `list_chats` or
`list_messages`. Reading the database does not send a read receipt. Unread counts reflect the history
and read events available to the linked device, not an authoritative phone badge.

**History.** `request_history` requests older messages before the oldest local message in a chat.
Keep the phone online and inspect `get_history_coverage` afterwards. Offline catch-up is distinct from
history import. To export one local chat as JSON Lines, run the following from `mcp-server`
and redirect to a private file **outside the checkout**:

```sh
uv run --locked whatsapp.py 15550100001@s.whatsapp.net
```

**Sending.** Use international phone numbers or exact JIDs. `send_message` and file tools accept
`reply_to_message_id` from the same chat. For group mentions, put `@15550100001` in the text and
include `15550100001@s.whatsapp.net` in `mentions`. Use `preview_url`, `preview_title` and optionally
`preview_description` to supply a link card without making the bridge fetch arbitrary URLs.
Successful sends return `message_id` and `chat_jid` and are indexed immediately. Acceptance by WhatsApp
does not prove delivery or display on a recipient's device. Check history before retrying a timeout.
The bridge permits a burst of 10 outgoing actions, replenishing one every two seconds.

Only your own text messages can be edited, and only your own messages can be revoked, subject to
WhatsApp's time limits. `delete_chat` is different: it requests deletion of **one direct conversation
and its media across linked devices**, then removes local indexed messages and corresponding cached
downloads. Review the chat first and pass its `last_message_id`. It does not purge backups or exports.

**Files.** Put a nonempty file of up to 64 MiB in the outbox and supply its absolute path. A file
attached to an AI chat is not necessarily a local file. `send_file` supports image, video and document
captions, raw audio and WebP stickers (`sticker=true`). `send_audio_message` sends Ogg Opus or converts
with FFmpeg, removing the temporary copy afterwards.

Incoming media is downloaded on demand to `downloads` inside the store. For a text reply to an image,
use the `quoted_id` of the original message. Expired downloads request a re-upload from the phone;
deleted or unavailable media may not be recoverable. View-once messages are placeholders only.
`view_media` sends image previews or sampled video frames to the MCP client.

**Transcription.** Install the optional dependencies with `uv sync --locked --extra transcription`
and add `"--extra", "transcription"` after `"run"` in the client arguments. Set `WHATSAPP_WHISPER_MODEL`
to an existing local CTranslate2 Whisper model directory. `transcribe_audio` processes one requested
voice note, audio file or video locally; it does not automatically download models or process every
incoming recording. Returned text is visible to the client.

## Docker

Build from the repository root. Pair once in the foreground, stop with Ctrl+C, then start the persistent
bridge with the same private volume. Do not publish any ports.

```sh
docker build -t whatsapp-mcp .
docker run --rm -it -v whatsapp-data:/data whatsapp-mcp
docker run -d --name whatsapp --restart unless-stopped -v whatsapp-data:/data whatsapp-mcp
```

Use `"command": "docker"` and `"args": ["exec", "-i", "whatsapp", "python", "/app/main.py"]`
in the MCP client. The bridge and MCP process use the same container-local paths, including
`/data/outbox`. Use `docker cp` to stage a file. Pass environment options to `docker run`.
The standard image includes FFmpeg but not the optional Whisper runtime.

## Troubleshooting and development

- No tools: check the path to `uv`, run `uv sync --locked` in `mcp-server`, then restart the
  client. A manually started stdio server waits for protocol input; do not paste logs into stdin.
- HTTP 401/404 or connection refused: check the store, port and running bridge version. The bridge uses
  its own private `bridge.token`, read automatically by the MCP process. It accepts non-browser clients
  on `127.0.0.1` only. `GET /api/status` and `GET /api/events` require this bearer token; the latter is a
  best-effort SSE stream of message, receipt and membership metadata, not a durable queue.
- Outdated client, socket closure or missing QR: run the pinned bridge with `go run .`, check access to
  WhatsApp and check Linked Devices. Restart after logout to pair again. Do not delete the databases as
  a first step. WhatsApp can change its protocol independently of this project.
- Development: run `go vet ./...` and `go test -count=1 -v ./...` in `bridge`. With `uv` on
  PATH, the integration test starts the real Python MCP client/server and Go HTTP handlers against
  temporary databases with a simulated WhatsApp transport. It does not use a personal account.
