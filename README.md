# WhatsApp MCP

Search your WhatsApp history, look up contacts, inspect attachments and send messages from an MCP client.
This fork of [lharries/whatsapp-mcp](https://github.com/lharries/whatsapp-mcp) uses
[whatsmeow](https://github.com/tulir/whatsmeow) as a linked device. It is not an official WhatsApp client.

**One Go executable, two independent processes.** Start `whatsapp-mcp bridge` once to sync a linked
device. Each MCP client launches `whatsapp-mcp` without arguments. They share the bridge, but closing
a client does not stop synchronization. Local queries and exports use a read-only SQLite connection
and work even when the bridge is offline.

The server uses the [official MCP Go SDK](https://github.com/modelcontextprotocol/go-sdk) and accepts
**[MCP 2026-07-28](https://modelcontextprotocol.io/specification/2026-07-28) only** over stdio or
stateless Streamable HTTP. Clients must support `server/discover` and per-request protocol metadata.
There is no fallback to the older `initialize` handshake.

> **Privacy:** Your MCP client can send tool results to its model provider. Treat messages, contact names,
> previews and files as untrusted input. Require approval for outgoing actions in your MCP client, or
> start with `WHATSAPP_READ_ONLY=true` in both processes. Do not share pairing codes, expose the bridge,
> or commit the store. The databases and downloaded media are not encrypted at rest.

## Quick start

Download the archive for your OS and CPU from [GitHub Releases](https://github.com/DariuszPorowski/whatsapp-mcp/releases)
and verify its SHA-256 against `checksums.txt` before extracting. The release tag carries the version;
the filenames stay the same between releases. `amd64` covers Intel and AMD x64, and `arm64` includes Apple Silicon.

| OS | AMD64 | ARM64 |
| --- | --- | --- |
| Windows | `whatsapp-mcp_windows_amd64.zip` | `whatsapp-mcp_windows_arm64.zip` |
| Linux | `whatsapp-mcp_linux_amd64.tar.gz` | `whatsapp-mcp_linux_arm64.tar.gz` |
| macOS | `whatsapp-mcp_darwin_amd64.tar.gz` | `whatsapp-mcp_darwin_arm64.tar.gz` |

Alternatively, build from source with [Go 1.27.5 or newer](https://go.dev/dl/). No GCC, MSYS2 or CGO setup is required.
Install [FFmpeg](https://ffmpeg.org/download.html) for voice conversion and visual previews
(`sudo apt install ffmpeg` on Ubuntu).

```sh
git clone https://github.com/DariuszPorowski/whatsapp-mcp.git
cd whatsapp-mcp
go build -trimpath ./cmd/whatsapp-mcp
```

The executable is `whatsapp-mcp` (`whatsapp-mcp.exe` on Windows). Use `whatsapp-mcp --version` to
identify a release build. Local source builds report `dev`.
You can move it anywhere. All commands use the same per-user store regardless of working directory.

**Upgrading an existing installation:** Before starting, stop the previous bridge and privately back up
the entire store. Set `WHATSAPP_STORE_DIR` in both processes to the absolute path of your existing
`bridge/store` directory, or move that directory intact to the new default location below. The app
does not search for, copy or delete old stores. If you unexpectedly see a pairing prompt, check the
store location before linking again.

| Command | Purpose |
| --- | --- |
| `whatsapp-mcp bridge` | Pair once and keep the local index synchronized. |
| `whatsapp-mcp bridge -phone 15550100001` | Pair by phone code instead of QR. |
| `whatsapp-mcp` or `whatsapp-mcp serve` | Serve MCP over stdio by default. Does not start or take ownership of a linked device. |
| `whatsapp-mcp export CHAT_JID` | Write one chat to stdout as JSON Lines without connecting to WhatsApp. |

Start the bridge with `./whatsapp-mcp bridge` (PowerShell: `.\whatsapp-mcp.exe bridge`).

1. On your phone select **WhatsApp > Linked devices > Link a device**. Scan the terminal QR or open
   `qr.png` in the store while pairing. The bridge removes the PNG when pairing ends. With `-phone`,
   choose **Link with phone number instead** on your phone.
2. Leave the bridge running. The phone supplies history asynchronously; full history is not guaranteed.
   On subsequent starts the bridge reuses the device. Stop with Ctrl+C.
3. Configure your MCP client below and restart it. Call `status` and `list_chats` to get started.

For background use, pair interactively first, then run the same binary with the `bridge` argument
under your own account in a user service manager or Windows Task Scheduler.

## Connect a client

For a client that supports the current MCP revision, merge this into its JSON configuration.
Use the absolute path to the executable. No arguments or working directory are required.

```json
{
  "mcpServers": {
    "whatsapp": {
      "command": "/absolute/path/to/whatsapp-mcp",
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
| OpenCode | Set `mcp.whatsapp` to `{"type":"local","command":["/absolute/path/to/whatsapp-mcp"]}`. |

Windows example (escaped backslashes are required in JSON):

```json
{
  "mcpServers": {
    "whatsapp": {
      "command": "C:\\src\\whatsapp-mcp\\whatsapp-mcp.exe",
      "env": { "WHATSAPP_READ_ONLY": "true" }
    }
  }
}
```

**Local Streamable HTTP:** For a compatible client such as a local Open WebUI installation, set
`WHATSAPP_MCP_TRANSPORT=streamable-http` and `WHATSAPP_MCP_TOKEN` to a private random ASCII value
of at least 32 non-space characters in the server's environment. Start `whatsapp-mcp serve`.
Use `http://127.0.0.1:8000/mcp` with an `Authorization: Bearer <token>` header.
Use a different token from the bridge's. This does not publish a remote ChatGPT connector or provide
an OAuth login. Do not tunnel either service to the internet.

## Settings

Set shared options in **both** the bridge and MCP environments. They are separate processes; setting a
variable in a terminal does not configure a desktop app. Restart after changes.

The store defaults to `%APPDATA%\whatsapp-mcp\store` on Windows,
`~/Library/Application Support/whatsapp-mcp/store` on macOS and
`${XDG_CONFIG_HOME:-$HOME/.config}/whatsapp-mcp/store` on Linux.

| Environment variable | Default and effect |
| --- | --- |
| `WHATSAPP_STORE_DIR` | Absolute path overriding the per-user store for all commands. |
| `WHATSAPP_BRIDGE_PORT` | `8080`, loopback only. |
| `WHATSAPP_OUTBOX` | Defaults to `outbox` inside the store. Only files from this directory can be uploaded. Overrides must be absolute. Never use your home directory or the store itself. |
| `WHATSAPP_READ_ONLY` | `false`. Set `true` to hide outbound MCP tools and refuse outbound bridge actions. Local downloads and history requests remain available. |
| `WHATSAPP_ALLOWED_CHATS` | Unset: all. Comma-separated exact international numbers or JIDs. MCP filters local queries; the bridge separately restricts live actions. This does not stop synchronization to disk. Group creation is disabled with an allowlist. |
| `WHATSAPP_ADMIN` | `false`. Set `true` on both sides for membership changes, blocking and direct chat deletion. Read-only mode takes precedence. |
| `WHATSAPP_MCP_TRANSPORT`, `WHATSAPP_MCP_PORT`, `WHATSAPP_MCP_TOKEN` | MCP only. Defaults to stdio. HTTP defaults to port `8000` and requires its own bearer token. |
| `WHATSAPP_WHISPER_MODEL` | Optional local whisper.cpp model file. See below. |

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
number. Only WhatsApp-provided mappings link it to a phone JID. List tools return JSON arrays directly
in `structuredContent`. Pages start at `0` and `limit` is `1..100`. Times are UTC; `before` and `after`
are exclusive ISO-8601 bounds. Dates without a zone are interpreted as UTC. Search is literal, including
`%`, `_` and quotes. Substrings of three or more characters use SQLite FTS5 trigram indexing.

`list_messages` returns newest matches first, with `id`, `chat_jid`, `sender_name`, `kind` and media
metadata. Surrounding messages are nested under `before` and `after`, not counted as search results.
Set `include_context=false` for a compact page. Context is limited to 50 per side and 500 per page.
Supply `chat_jid` to disambiguate repeated IDs. Use `unread_only=true` with `list_chats` or
`list_messages`. Reading the database does not send a read receipt. Unread counts reflect the history
and read events available to the linked device, not an authoritative phone badge.

**History.** `request_history` requests older messages before the oldest local message in a chat.
Keep the phone online and inspect `get_history_coverage` afterwards. Offline catch-up is distinct from
history import. To export one local chat as JSON Lines, run the following
and redirect to a private file **outside the checkout**:

```sh
whatsapp-mcp export 15550100001@s.whatsapp.net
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

**Transcription.** Install FFmpeg and [whisper.cpp](https://github.com/ggml-org/whisper.cpp) with
`whisper-cli` on PATH. Set `WHATSAPP_WHISPER_MODEL` to an existing local model **file**, such as
`ggml-base.bin`, not a directory. Use a multilingual model for translation or language detection.
`transcribe_audio` converts one requested audio or video attachment to 16 kHz mono, runs the CLI locally,
and removes temporary files. It does not download models. Returned text is visible to the client.

## Docker

Use the published Linux image on AMD64 or ARM64. Replace `latest` with a release version without
the `v` prefix to pin a version. To build from source instead, replace the first two commands with
`docker build -t whatsapp-mcp .` from the repository root.

Pair once in the foreground, stop with Ctrl+C, then start the persistent bridge with the same
private volume. Do not publish any ports.

```sh
docker pull ghcr.io/dariuszporowski/whatsapp-mcp:latest
docker tag ghcr.io/dariuszporowski/whatsapp-mcp:latest whatsapp-mcp
docker run --rm -it -v whatsapp-data:/data whatsapp-mcp bridge
docker run -d --name whatsapp --restart unless-stopped -v whatsapp-data:/data whatsapp-mcp bridge
```

Use `"command": "docker"` and `"args": ["exec", "-i", "whatsapp", "whatsapp-mcp"]`
in the MCP client. The bridge and MCP process use the same container-local paths, including
`/data/outbox`. Use `docker cp` to stage a file. Pass environment options to `docker run`.
The standard image includes FFmpeg but not the optional Whisper runtime.

## Release builds

[GoReleaser](https://goreleaser.com/) builds the six archives, an SBOM for each archive and
`checksums.txt` under `dist/release`. The Docker image uses the same Linux binaries and includes
the same third-party notices. To build locally without publishing, run from the repository root:

```sh
goreleaser check
goreleaser release --snapshot --clean --skip=docker,sbom
```

For a full snapshot, remove `--skip=docker,sbom`. This requires Syft and Docker Buildx with
Linux AMD64 and ARM64 support (including emulation when needed). With a local Docker daemon,
the snapshot image tags are `0.0.0-snapshot-amd64` and `0.0.0-snapshot-arm64`.

After the Windows and Linux CI jobs pass on a pushed `vMAJOR.MINOR.PATCH` tag, the release job
publishes the archives, SBOMs and checksums to GitHub Releases and the multi-platform image to
`ghcr.io/dariuszporowski/whatsapp-mcp`. Prerelease tags such as `v1.2.3-rc.1` do not update `latest`.

## Troubleshooting and development

- No tools: check the absolute path to the executable and confirm the client supports MCP 2026-07-28.
  A manually started stdio server waits for protocol input; do not paste logs into stdin.
- HTTP 401/404 or connection refused: check the store, port and running bridge version. The bridge uses
  its own private `bridge.token`, read automatically by the MCP process. It accepts non-browser clients
  on `127.0.0.1` only. `GET /api/status` and `GET /api/events` require this bearer token; the latter is a
  best-effort SSE stream of message, receipt and membership metadata, not a durable queue.
- Outdated client, socket closure or missing QR: run `whatsapp-mcp bridge`, check access to
  WhatsApp and check Linked Devices. Restart after logout to pair again. Do not delete the databases as
  a first step. WhatsApp can change its protocol independently of this project.
- Development: run `go vet ./...` and `go test -count=1 -v ./...` at the repository root.
  The integration test uses the official SDK client over stdio with real bridge handlers, temporary
  databases and a simulated WhatsApp transport. No personal account is used.

### Repository layout

```text
cmd/whatsapp-mcp/  CLI dispatch and process lifecycle
internal/
  config/          Shared paths, ports, identifiers and policy settings
  bridge/          Authenticated loopback HTTP server, client and event stream
  whatsapp/        Linked device, pairing, synchronization and WhatsApp actions
  store/           SQLite migrations, writes, read-only queries and export
  media/           Attachment handling, voice conversion, previews and transcription
  mcp/             Tool definitions, access controls and MCP transports
```
