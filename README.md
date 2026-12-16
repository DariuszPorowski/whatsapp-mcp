# WhatsApp MCP

Search chats, read messages and send replies from an MCP client. The bridge syncs WhatsApp
to a local SQLite database. You can search and export saved messages while the bridge is offline.

This unofficial [fork](https://github.com/lharries/whatsapp-mcp) uses
[whatsmeow](https://github.com/tulir/whatsmeow) and the [Go MCP SDK](https://github.com/modelcontextprotocol/go-sdk).
Your client must support [MCP 2026-07-28](https://modelcontextprotocol.io/specification/2026-07-28).

## Start without a terminal

Download your archive from [GitHub Releases](https://github.com/DariuszPorowski/whatsapp-mcp/releases),
check its SHA-256 against `checksums.txt` and extract it. Choose `amd64` for Intel or AMD x64,
or `arm64` for Apple Silicon and other ARM64 computers.

| Platform | First launch |
| --- | --- |
| Windows | Double-click `whatsapp-mcp.exe`. For a Start menu shortcut, right-click `install.ps1` and choose **Run with PowerShell 7** if available. |
| macOS | Move `WhatsApp MCP.app` to Applications and open it. |
| Linux | Keep the extracted files together. Run `install.sh` as a program to add WhatsApp MCP to your applications menu. You need `xdg-open`. |

The app opens a local page in your browser. On your phone, go to **WhatsApp > Linked devices > Link a device**
and scan the QR code. Turn on **Start at sign-in** if you want the bridge to start automatically.

**Connected** means your phone is linked. The panel shows when you can search saved messages.
It also shows the last phone history sync and the number of offline events replayed.
Those events include receipts and notifications, so the count isn't a message total.

Choose **Set up MCP client**, pick your app and select the chats it can read. Save the selection,
close the client and choose **Add to client**. Reopen the client. The panel shows the first
connection and when the client last used a tool or prompt.

Closing the tab keeps the bridge running. Reopen the panel from the tray, Mac menu bar or
Linux applications menu. If you move the app, update your client's path and choose **Repair startup**
if prompted.

The optional Windows installer requires [PowerShell 7](https://github.com/PowerShell/PowerShell/releases/latest)
(`pwsh`). Run `pwsh -NoProfile -File .\install.ps1` from the extracted folder to install in
`%LOCALAPPDATA%\Programs\WhatsApp MCP`. Add `-NoLaunch` to skip opening the app.
Quit the app and close your MCP clients before reinstalling.

## Uninstall

Quit WhatsApp MCP, close your MCP clients and remove the `whatsapp` entry from their settings.
Run the uninstaller from the extracted release:

| Platform | What to do |
| --- | --- |
| Windows | Run `uninstall.ps1` with PowerShell 7. The installer also keeps a copy in `%LOCALAPPDATA%\Programs\WhatsApp MCP`. For a portable copy, delete the extracted executable yourself. |
| macOS | Double-click `uninstall.command` and confirm the app path to move it to the Trash. |
| Linux | Run `uninstall.sh` to remove the applications menu entry, then delete the extracted files. |

Each uninstaller turns off **Start at sign-in** and keeps your local data. To unlink the device,
open **WhatsApp > Linked devices** on your phone and log it out.

## Connect your MCP client

The panel supports Claude Desktop, ChatGPT Desktop/Codex, GitHub Copilot (including VS Code),
Cursor/Grok Build and Google Antigravity. It generates TOML for Codex and JSON for the others.
It preserves other servers and won't replace an existing `whatsapp` entry. For an existing
configuration or **Generic (stdio)**, use **Copy config** and merge the entry yourself.

**Read only** is the default. **Draft only** lets the assistant leave a draft for you to copy.
**Send with my approval** adds a send button in the desktop panel, never in the assistant.
Changing access cancels pending drafts and stops old clients from reading more. Restart the
client to use the new settings. **Revoke access** disables the profile.

Each setup option has one local profile. Apps sharing the same config share its permissions.
Older manual entries without `WHATSAPP_PROFILE` are **unmanaged**. Replace them to apply the
chat picker and approval flow. Profiles limit this server's MCP calls, not other programs
with direct access to your files.

## Catch up and follow up

Open **Catch up** in the tray and choose chats for your own review. The first review covers
24 hours. **View source** opens the saved message. Only **Caught up** advances the checkpoint
for displayed updates. It never sends read receipts. Flags for requests, changed plans and
open questions are suggestions, not confirmed commitments.

Use **Set reminder** on a source, or **Follow-ups > Find a message** for older messages.
You can snooze or finish a reminder and see recent replies. Notes stay in the local panel.
Keep the desktop app running for tray notifications.

Try asking: "Use `catch_up` to show requests I haven't answered. Cite the chat and message
for each. Don't send anything." Managed clients default to their permitted chats. To request
the next page, pass `next` as `after_sequence`. Use `get_message_context` to check a source.

In draft modes, `draft_message` takes `chat_jid`, a unique `request_id`, and text or one
outbox attachment. Reuse the same ID on retries. Open **Review drafts** to verify the
recipient, text, file and recent changes. `draft_status` reports the outcome. An interrupted
or uncertain send can't be approved twice. Check WhatsApp before creating a replacement.

`status` distinguishes direct sending (`can_send`) from `can_request_approval`.
The bridge's read-only setting blocks both. Managed profiles never expose direct write tools.
Send tools return `message_id` when WhatsApp accepts an action. If `indexed` is false,
the local copy failed. **Don't resend.** If a request times out, check the chat first.

## Working with chats

| Goal | Use |
| --- | --- |
| Fill a gap in history | `request_history` with `before_message_id` or `before_date`. A date selects the first saved message at or after that time. With neither, the request starts at the oldest saved message. Check `get_history_coverage` after the phone responds. |
| Find a message | `list_messages` with `mentioned_me`, `voice_only` or `include_quote`. Search uses literal substrings by default. `search_mode: "all_terms"` matches terms in any order and ranks results. Contact and chat names also match without accents. |
| Check a decision | `get_message_context` includes current reactions and locally observed poll totals. Unreadable votes count as unknown. Direct messages show delivery, read and played times when available. |
| Check membership | `get_shared_groups` checks live membership. `get_contact_chats` shows where a contact posted. `get_group_members` returns the topic, creation time and a page of members. |
| Organize chats | `mute_chat` takes `muted` and an optional `until` with a timezone. `archive_chat` takes `archived`. Set either flag to `false` to undo it. Archiving also unpins the chat. |
| Draft without sending | In clients that support MCP prompts, choose `summarize_chat` or `draft_safe_reply` and provide the chat ID. Drafts also require a message ID. |

Recent lists omit surrounding messages. Filtered results include them unless `include_context`
is false. For shortened results, pass `next_offset` as `offset` instead of `page`. Continue long
messages with `get_message_context` and `content_offset` set to `next_content_offset`.
If surrounding messages were shortened, use `continue_before_id` or `continue_after_id`
as the next `message_id` in that chat.

`download_media` returns `file_path`. Use `skip_retry: true` to avoid waiting for an expired
attachment. The bridge saves late phone responses for your next attempt. `process_voice_notes`
downloads up to 10 notes per page, skips phone retries unless `retry_expired` is true and
reports progress. Set `transcribe: true` to save and reuse local transcripts. For one file,
`transcribe_audio` only saves a transcript with `cache: true`.

**Privacy:** Your client may send tool results to its model provider. Treat incoming messages and
files as untrusted. Keep pairing codes private. The app stores messages and downloads unencrypted.
Do not expose the bridge or MCP server to the internet.

## Terminal and Docker

Only one desktop or terminal bridge can use a store at a time. Multiple MCP clients can share it.
For unmanaged stdio, point your client at the executable with no arguments. Set
`WHATSAPP_READ_ONLY=true` to hide write tools and `WHATSAPP_ALLOWED_CHATS` to restrict reads.
Without those settings, manual clients can read all indexed chats and request writes directly.
Run `whatsapp-mcp bridge` instead of desktop mode. Scan the QR code in the terminal or use
`whatsapp-mcp bridge -phone 15550100001` to pair by phone number. Stop with Ctrl+C.
`whatsapp-mcp desktop` opens the graphical controls. `whatsapp-mcp export CHAT_JID` writes JSON Lines.

For Docker, pair in the foreground, press Ctrl+C, then restart with the same volume:

```sh
docker pull ghcr.io/dariuszporowski/whatsapp-mcp:latest
docker tag ghcr.io/dariuszporowski/whatsapp-mcp:latest whatsapp-mcp
docker run --rm -it -v whatsapp-data:/data whatsapp-mcp bridge
docker run -d --name whatsapp --restart unless-stopped -v whatsapp-data:/data whatsapp-mcp bridge
```

Set `"command": "docker"` and `"args": ["exec", "-i", "whatsapp", "whatsapp-mcp"]` in the client.
No published ports are needed.

## Local storage

In the panel, open **Local storage** to review cached downloads and confirm removal.
Older attachments may no longer be available on the phone. Cleanup leaves your messages,
outbox and exports alone.

Choose **Create verified backup** or run `whatsapp-mcp backup`. The unencrypted snapshot in
`backups` includes the whole message index, media metadata and cached transcripts. It excludes
downloaded files, device credentials and `desktop.db` (profiles, review checkpoints, private
reminders and draft decisions). To restore, set `WHATSAPP_STORE_DIR` to an empty
directory and run `whatsapp-mcp restore FILE`. Use the restored index offline or link the
same account before syncing.

## Settings

Set shared options in both the bridge and the MCP client. Restart both after changes.

| Variable | Purpose |
| --- | --- |
| `WHATSAPP_STORE_DIR` | Absolute path to the device store. Use the same directory for the bridge and its MCP clients. |
| `WHATSAPP_BRIDGE_PORT` | Local bridge port, default `28741`. Use a separate port and store for each account. |
| `WHATSAPP_READ_ONLY` | Set `true` in a client to hide write tools, or on the bridge to block writes from every client. |
| `WHATSAPP_ALLOWED_CHATS` | Comma-separated phone numbers or JIDs. Restricts access but does not stop sync to disk. |
| `WHATSAPP_ADMIN` | Set `true` to allow group membership changes, blocking and direct chat deletion. |
| `WHATSAPP_OUTBOX` | Absolute upload directory. Defaults to `outbox` in the store. Only files up to 64 MiB are accepted. |
| `WHATSAPP_EVENT_REPLAY` | Set `true` on the bridge only if a local event consumer needs replay. Keeps the latest 512 event records (IDs and metadata, no message bodies) in `events.db`. Resume `/api/events` with `Last-Event-ID`. HTTP 409 means refresh from the index. |

The default store is `%APPDATA%\whatsapp-mcp\store` on Windows,
`~/Library/Application Support/whatsapp-mcp/store` on macOS and
`${XDG_CONFIG_HOME:-$HOME/.config}/whatsapp-mcp/store` on Linux.
The bridge upgrades versioned indexes in place. Start it before updating your MCP clients.
It won't convert unversioned databases. Older messages gain new metadata only if WhatsApp replays it.

For local Streamable HTTP, set `WHATSAPP_MCP_TRANSPORT=streamable-http` and `WHATSAPP_MCP_TOKEN`
to a private random ASCII token of at least 32 non-space characters. Run `whatsapp-mcp serve`.
Connect to `http://127.0.0.1:28742/mcp` with `Authorization: Bearer <token>`. Set `WHATSAPP_MCP_PORT`
to change the port.

Install [FFmpeg](https://ffmpeg.org/download.html) for voice conversion, animated GIF sends and previews. Local transcription
also needs [whisper-cli](https://github.com/ggml-org/whisper.cpp) and `WHATSAPP_WHISPER_MODEL`
set to a model file such as `ggml-base.bin`.

## Build from source

Install [Go 1.27.5 or newer](https://go.dev/dl/), then run:

```sh
git clone https://github.com/DariuszPorowski/whatsapp-mcp.git
cd whatsapp-mcp
go build -trimpath ./cmd/whatsapp-mcp
```

Run `go test -count=1 -v ./...` from the repository root. To build all six archives locally
without publishing, use [GoReleaser](https://goreleaser.com/):

```sh
goreleaser check
goreleaser release --snapshot --clean --skip=docker,sbom
```
