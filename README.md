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
Choose **Set up MCP client**, pick your app and copy the read-only config. The panel shows
which file to edit and how to restart the client. You can also open setup from the tray.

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
For another local client, choose **Generic (stdio)**.

For manual setup, use the same executable with no arguments. Replace the path in this example.
On macOS, point it at `/Applications/WhatsApp MCP.app/Contents/MacOS/whatsapp-mcp`.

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

On Windows, escape backslashes in JSON: `"C:\\src\\whatsapp-mcp\\whatsapp-mcp.exe"`.
Keep any existing servers, save the file and restart your client.

Try asking: "Use WhatsApp's `status` tool to check the connection and tell me if you can send
messages. Don't open any chats or send anything."

`status` reports `can_send`. Either `mcp_read_only` or `bridge_read_only` makes `read_only` true.
To send messages, turn off read-only mode on both sides and require approval in your client.
Send tools return `message_id`. `download_media` returns `file_path`.

`list_messages` returns recent messages without extra context. Filtered results include surrounding
messages. Set `include_context` to override either default.

**Privacy:** Your client may send tool results to its model provider. Treat incoming messages and
files as untrusted. Keep pairing codes private. The app stores messages and downloads unencrypted.
Do not expose the bridge or MCP server to the internet.

## Terminal and Docker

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

The default store is `%APPDATA%\whatsapp-mcp\store` on Windows,
`~/Library/Application Support/whatsapp-mcp/store` on macOS and
`${XDG_CONFIG_HOME:-$HOME/.config}/whatsapp-mcp/store` on Linux.
The bridge creates a new index in an empty store. It won't convert unversioned message databases.

For local Streamable HTTP, set `WHATSAPP_MCP_TRANSPORT=streamable-http` and `WHATSAPP_MCP_TOKEN`
to a private random ASCII token of at least 32 non-space characters. Run `whatsapp-mcp serve`.
Connect to `http://127.0.0.1:28742/mcp` with `Authorization: Bearer <token>`. Set `WHATSAPP_MCP_PORT`
to change the port.

Install [FFmpeg](https://ffmpeg.org/download.html) for voice conversion and previews. Local transcription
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
