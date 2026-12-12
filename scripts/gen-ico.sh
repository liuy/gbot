#!/bin/bash
# Regenerate rsrc_windows_amd64.syso from icon.ico (icon.ico itself comes
# from scripts/gen-icon.py) using the Wails v3 official CLI command.
set -e
DIR="$(dirname "$0")/../cmd/gbot"

wails3 generate syso -arch amd64 \
  -icon "${DIR}/icon.ico" \
  -manifest "${DIR}/gbot.manifest" \
  -out "${DIR}/rsrc_windows_amd64.syso"
