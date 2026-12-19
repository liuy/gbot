#!/bin/bash
# Regenerate rsrc_windows_amd64.syso from icon.ico (icon.ico itself comes
# from scripts/gen-icon.py) using the Wails v3 official CLI command.
# info.json carries the VERSIONINFO strings (FileDescription etc.) — without
# it Windows surfaces the bare process name ("gbot") in the microphone-use
# indicator and volume mixer instead of the product name.
set -e
DIR="$(dirname "$0")/../cmd/gbot"

wails3 generate syso -arch amd64 \
  -icon "${DIR}/icon.ico" \
  -manifest "${DIR}/gbot.manifest" \
  -info "${DIR}/info.json" \
  -out "${DIR}/rsrc_windows_amd64.syso"
