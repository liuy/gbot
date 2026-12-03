#!/usr/bin/env bash
# Build gbot's Windows NSIS installer:
#   dist/gbot.exe  (NSIS installer, not the raw binary)
# Bundle layout: gbot.exe (Wails binary) at root, PortableGit unpacked
# as-is, rg.exe + Node.js in bin/, the three plugins under plugins/ (the
# browser one with its vendored playwright-mcp tree), and the Open Connector
# binary under oc-cache/ — staged there so makensis copies it into
# $INSTDIR\bin, where GBOT_BIN_DIR points the daemon. NSIS handles
# install/uninstall/registry natively. NSIS compiles the installer from
# scripts/gbot.nsi.
# Cache: ~/.gbot/cache/package/ (versioned filenames, never auto-cleaned).
set -euo pipefail

VERSION="${1:-0.0.0-dev}"
ROOT="$(cd "$(dirname "$0")/.." && pwd)"
BUILD="${ROOT}/build"
STAGING="${BUILD}/staging"
DIST="${ROOT}/dist"
CACHE="${HOME}/.gbot/cache/package"

PORTABLEGIT_URL="https://github.com/git-for-windows/git/releases/download/v2.55.0.windows.3/PortableGit-2.55.0.3-64-bit.7z.exe"
PORTABLEGIT_CACHE="${CACHE}/PortableGit-2.55.0.3.7z.exe"
RIPGREP_URL="https://github.com/BurntSushi/ripgrep/releases/download/15.2.0/ripgrep-15.2.0-x86_64-pc-windows-msvc.zip"
RIPGREP_CACHE="${CACHE}/ripgrep-15.2.0-x86_64-pc-windows-msvc.zip"
NODE_VERSION=v26.14.0
NODE_URL="https://nodejs.org/dist/${NODE_VERSION}/node-${NODE_VERSION}-win-x64.zip"
NODE_CACHE="${CACHE}/node-${NODE_VERSION}-win-x64.zip"
NODE_SUMS_URL="https://nodejs.org/dist/${NODE_VERSION}/SHASUMS256.txt"
NODE_SUMS_CACHE="${CACHE}/node-${NODE_VERSION}-SHASUMS256.txt"

require() { command -v "$1" >/dev/null 2>&1 || { echo "ERROR: $1 not found. $2" >&2; exit 1; }; }
require 7z       "Install p7zip-full (Debian: sudo apt install p7zip-full)"
require curl     "Install curl"
require unzip    "Install unzip"
require makensis "Install NSIS (Debian: sudo apt install nsis)"
require python3  "Install python3"
require sha256sum "Install coreutils"

# The connector binary is read from the apps manifest so the installer and
# the manifest cannot drift; the asset tokens are expanded for this one
# fixed target (windows/x64).
read -r OC_NAME OC_VERSION OC_URL OC_SUMS < <(python3 - "${ROOT}/plugins/apps/plugin.json" <<'PY'
import json, sys
b = json.load(open(sys.argv[1]))["services"]["oc"]["binary"]
def expand(u):
    return u.replace("${OS}", "windows").replace("${ARCH}", "x64").replace("${EXE}", ".exe")
print(b["name"], b["version"], expand(b["url"]), expand(b["sha256sums"]))
PY
)
OC_CACHE="${CACHE}/${OC_NAME}-windows-x64.exe"
OC_SUMS_CACHE="${CACHE}/${OC_NAME}-SHA256SUMS"

# verify_sum fails the build unless file's sha256 matches the line naming it
# in a sha256sum-style sums file — the installer is the only OC fetcher.
verify_sum() {
    local want
    want="$(awk -v n="$(basename "$1")" '{sub(/^\*/, "", $2)} $2 == n {print $1}' "$2")"
    [ -n "${want}" ] || { echo "ERROR: ${2} has no entry for $(basename "$1")" >&2; exit 1; }
    echo "${want}  ${1}" | sha256sum -c --quiet - || { echo "ERROR: checksum mismatch for ${1}" >&2; exit 1; }
}

# Detect NSIS plugin directory (Linux + Windows paths)
NSIS_HOME=""
for d in "/usr/share/nsis" "/usr/local/share/nsis" "C:/Program Files (x86)/NSIS" "C:/Program Files/NSIS"; do
    if [ -d "$d/Plugins" ]; then NSIS_HOME="$d"; break; fi
done
if [ -z "$NSIS_HOME" ]; then
    echo "ERROR: NSIS installation not found" >&2; exit 1
fi

# Prerequisite: EnVar NSIS plugin must be installed (for PATH manipulation).
# Linux: download EnVar_plugin.zip from https://nsis.sourceforge.io/EnVar_plug-in
#   sudo unzip EnVar_plugin.zip -d /usr/share/nsis/
# Windows: extract to C:\Program Files (x86)\NSIS\
if ! ls "${NSIS_HOME}/Plugins/x86-unicode/EnVar.dll" >/dev/null 2>&1 \
   && ! ls "${NSIS_HOME}/Plugins/amd64-unicode/EnVar.dll" >/dev/null 2>&1; then
    echo "ERROR: EnVar NSIS plugin not found in ${NSIS_HOME}/Plugins/" >&2
    echo "  Download: https://nsis.sourceforge.io/EnVar_plug-in" >&2
    echo "  Extract to ${NSIS_HOME}/" >&2
    exit 1
fi

mkdir -p "${CACHE}"
rm -rf "${STAGING}" "${DIST}"
mkdir -p "${STAGING}" "${DIST}"

# 1. Build frontend
echo "Building WUI frontend..."
cd "${ROOT}/web/ui" && npm install && npm run build
gzip -kf "${ROOT}/pkg/wui/assets/index.html"

# 2. Build gbot.exe (cross-compile from Linux, or native on Windows)
echo "Building gbot.exe..."
cd "${ROOT}"
CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -ldflags="-s -w -H windowsgui" -o "${STAGING}/gbot.exe" ./cmd/gbot/

# 3. Download + extract PortableGit
if [ ! -f "${PORTABLEGIT_CACHE}" ]; then
    echo "Downloading PortableGit 2.55.0.3..."
    curl -fL --retry 3 -o "${PORTABLEGIT_CACHE}" "${PORTABLEGIT_URL}"
fi
echo "Extracting PortableGit..."
7z x -o"${STAGING}" -y "${PORTABLEGIT_CACHE}" >/dev/null
rm -f "${STAGING}/git-bash.exe" "${STAGING}/git-cmd.exe" "${STAGING}/post-install.bat" "${STAGING}/LICENSE.txt" "${STAGING}/README.portable"

# 4. Download + stage ripgrep
if [ ! -f "${RIPGREP_CACHE}" ]; then
    echo "Downloading ripgrep 15.2.0..."
    curl -fL --retry 3 -o "${RIPGREP_CACHE}" "${RIPGREP_URL}"
fi
RG_TMP="$(mktemp -d)"
trap 'rm -rf "${RG_TMP}"' EXIT
unzip -o -q "${RIPGREP_CACHE}" -d "${RG_TMP}"
RG_EXE="$(find "${RG_TMP}" -type f -name 'rg.exe' | head -n1)"
if [ -z "${RG_EXE}" ]; then
    echo "ERROR: rg.exe not found in ${RIPGREP_CACHE}" >&2
    exit 1
fi
cp "${RG_EXE}" "${STAGING}/bin/rg.exe"

# 4b. Download + stage Node.js (the browser plugin's `command: node`
# fallback: a pre-installed system Node on PATH still wins). The .cmd shims
# resolve %~dp0\node.exe and %~dp0\node_modules\npm\bin\npm-cli.js, so they
# must sit beside node.exe in bin/. LICENSE is Node's MIT notice, which any
# redistribution of node.exe carries.
if [ ! -f "${NODE_CACHE}" ]; then
    echo "Downloading Node.js ${NODE_VERSION}..."
    curl -fL --retry 3 -o "${NODE_CACHE}" "${NODE_URL}"
fi
if [ ! -f "${NODE_SUMS_CACHE}" ]; then
    curl -fL --retry 3 -o "${NODE_SUMS_CACHE}" "${NODE_SUMS_URL}"
fi
verify_sum "${NODE_CACHE}" "${NODE_SUMS_CACHE}"
echo "Extracting Node.js..."
NODE_TMP="$(mktemp -d)"
trap 'rm -rf "${RG_TMP}" "${NODE_TMP}"' EXIT
unzip -o -q "${NODE_CACHE}" -d "${NODE_TMP}"
cp -r "${NODE_TMP}/node-${NODE_VERSION}-win-x64"/{node.exe,npm,npm.cmd,npx,npx.cmd,LICENSE,node_modules} "${STAGING}/bin/"

# 4c. Download the Open Connector binary (staged for the installer's
# $INSTDIR\bin; ~250 MB).
if [ ! -f "${OC_CACHE}" ]; then
    echo "Downloading ${OC_NAME} ${OC_VERSION} (${OC_URL})..."
    curl -fL --retry 3 -o "${OC_CACHE}" "${OC_URL}"
fi
if [ ! -f "${OC_SUMS_CACHE}" ]; then
    curl -fL --retry 3 -o "${OC_SUMS_CACHE}" "${OC_SUMS}"
fi
verify_sum "${OC_CACHE}" "${OC_SUMS_CACHE}"

# 5. Stage plugins — per-directory copy only: plugins/data holds user
# data (the OC data dir and secrets) and must never enter the bundle. The
# browser plugin's MCP server is vendored from its lockfile first; the tree
# carries no platform binaries, so a Linux-built tree is what ships.
(cd "${ROOT}/plugins/browser" && npm ci --omit=dev --ignore-scripts)
mkdir -p "${STAGING}/plugins"
cp -r "${ROOT}/plugins/apps" "${STAGING}/plugins/apps"
cp -r "${ROOT}/plugins/terminal" "${STAGING}/plugins/terminal"
cp -r "${ROOT}/plugins/browser" "${STAGING}/plugins/browser"
# Symlinks makensis would follow (and resolve to the build host's paths).
rm -rf "${STAGING}/plugins/browser/node_modules/.bin"
mkdir -p "${STAGING}/oc-cache/bin/${OC_NAME}/${OC_VERSION}"
cp "${OC_CACHE}" "${STAGING}/oc-cache/bin/${OC_NAME}/${OC_VERSION}/${OC_NAME}.exe"

# 6. Verify bundle
echo "Verifying bundle contents..."
for f in gbot.exe bin/bash.exe bin/rg.exe bin/git.exe usr/bin/ls.exe mingw64/bin/git.exe \
    bin/node.exe bin/npm.cmd bin/npx.cmd bin/LICENSE \
    plugins/apps/plugin.json plugins/terminal/plugin.json plugins/browser/plugin.json \
    plugins/browser/node_modules/@playwright/mcp/cli.js \
    "oc-cache/bin/${OC_NAME}/${OC_VERSION}/${OC_NAME}.exe"; do
    [ -f "${STAGING}/${f}" ] || { echo "ERROR: missing ${f}" >&2; exit 1; }
done
[ ! -e "${STAGING}/plugins/browser/node_modules/.bin" ] || { echo "ERROR: node_modules/.bin symlinks must not ship" >&2; exit 1; }
# data/ is runtime state (OC data dir, secrets) and must never ship.
[ ! -e "${STAGING}/plugins/data" ] || { echo "ERROR: plugins/data must not ship" >&2; exit 1; }

# 7. Build NSIS installer (solid LZMA: Node and the connector barely
# compress under zlib; makensis takes minutes).
echo "Building NSIS installer..."
makensis -V2 -DOC_VERSION="${OC_VERSION}" "${ROOT}/scripts/gbot.nsi"

# 8. Installer content check: the archive must hold every staged file plus
# gbot.exe and the embedded $PLUGINSDIR/EnVar.dll — no more, no fewer. A
# makensis or script change that starts skipping extension-less files
# (LICENSE, NOTICE) under node_modules fails the count by thousands.
echo "Checking installer contents..."
ENTRIES="$(7z l "${DIST}/gbot.exe" | awk '/ [0-9]+ files?$/ {print $(NF-1)}' | tail -1)"
STAGED="$(find "${STAGING}"/{bin,usr,mingw64,etc,plugins/apps,plugins/terminal,plugins/browser,oc-cache} -type f | wc -l)"
if [ "${ENTRIES}" -ne $((STAGED + 2)) ]; then
    echo "ERROR: installer lists ${ENTRIES} files, want ${STAGED} staged + 2 (gbot.exe, EnVar.dll)" >&2
    exit 1
fi
7z l "${DIST}/gbot.exe" | grep -q 'PLUGINSDIR/EnVar.dll' || { echo "ERROR: EnVar.dll missing from the installer" >&2; exit 1; }
echo "Installer carries ${ENTRIES} files (${STAGED} staged + gbot.exe + EnVar.dll)."

echo ""
echo "Built: ${DIST}/gbot.exe"
ls -lh "${DIST}/gbot.exe"
