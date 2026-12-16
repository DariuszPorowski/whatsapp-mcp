#!/bin/sh
set -eu

data=${XDG_DATA_HOME:-"${HOME:?}/.local/share"}
config=${XDG_CONFIG_HOME:-"${HOME:?}/.config"}
for dir in "$data" "$config"; do
    case "$dir" in
        /*) ;;
        *)
            echo "Expected an absolute XDG directory: $dir" >&2
            exit 1
            ;;
    esac
done

for file in "$config/autostart/whatsapp-mcp.desktop" "$data/applications/whatsapp-mcp.desktop"; do
    if [ -f "$file" ] && [ ! -L "$file" ] && grep -Fxq 'Name=WhatsApp MCP' "$file"; then
        rm -- "$file"
    fi
done

echo 'Removed the WhatsApp MCP menu and sign-in entries. You can now delete the extracted files.'
