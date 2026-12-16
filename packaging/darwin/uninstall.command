#!/bin/sh
set -eu

if [ "$(uname -s)" != Darwin ]; then
    echo 'This uninstaller runs on macOS only.' >&2
    exit 1
fi

label=com.github.DariuszPorowski.whatsapp-mcp
agent="${HOME:?}/Library/LaunchAgents/$label.plist"
service="gui/$(id -u)/$label"

for app in "$HOME/Applications/WhatsApp MCP.app" "/Applications/WhatsApp MCP.app" "$(dirname "$0")/WhatsApp MCP.app"; do
    [ -d "$app" ] || continue
    if [ -L "$app" ] || [ "$(plutil -extract CFBundleIdentifier raw -o - "$app/Contents/Info.plist")" != "$label" ]; then
        echo "Cannot verify the app at $app. Nothing was removed." >&2
        exit 1
    fi
    osascript - "$app" << 'APPLESCRIPT'
on run argv
    set appPath to item 1 of argv
    display dialog ("Move " & appPath & " to the Trash and turn off Start at sign-in? Your messages and linked device will stay on this Mac.") buttons {"Cancel", "Uninstall"} default button "Cancel" cancel button "Cancel"
    set appFile to POSIX file appPath as alias
    tell application "Finder" to delete appFile
end run
APPLESCRIPT
    break
done

if launchctl print "$service" > /dev/null 2>&1; then
    launchctl bootout "$service"
fi
if [ -f "$agent" ] && [ ! -L "$agent" ] && [ "$(plutil -extract Label raw -o - "$agent")" = "$label" ]; then
    rm "$agent"
fi
echo 'WhatsApp MCP no longer starts at sign-in. Your linked device and local data are unchanged.'
