#!/bin/sh
set -eu
exec "$(dirname "$0")/whatsapp-mcp" desktop -install
