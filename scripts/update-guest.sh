#!/usr/bin/env bash
# One-command GBot updater for a Windows guest VM.
#
#   scripts/update-guest.sh [options] [installer.exe]   # default: dist/gbot.exe
#
# Copies the installer to the SMB share, arms the guest-side payload
# (gb-update.ps1), triggers it through the guest daemon's cua MCP endpoint —
# cmd /c powershell -File straight off the share: zero keystrokes, no
# ShellExecute zone prompt — then waits for the guest-written verdict and
# the restarted daemon's health.
#
# Every step the old hand-rolled flow left to luck is closed here:
#   - no typed commands (keystrokes drop or reorder characters; the one
#     hand-typed attempt failed on exactly that)
#   - no ShellExecute of the share file (a dotted UNC path raises the
#     Open-File security warning and blocks on a click)
#   - no reliance on the cua channel after launch (the payload kills the
#     daemon it rode in on; it is independent and reports via the share)
#   - MD5-verified at every hop: share copy, local copy, installed exe
#
# One run at a time, and INSTALLER must live outside SHARE: the installer is
# copied into the share under a fixed name, so a same-file copy fails.
set -euo pipefail

usage() {
    cat <<EOF
Usage: scripts/update-guest.sh [options] [installer.exe]

  --guest ADDR[:PORT]       guest daemon address (default 172.17.0.3:8765)
  --share DIR               host side of the SMB share
                            (default /home/yliu/apps/win11/data)
  --share-unc UNC           guest side of the same share
                            (default \\\\host.lan\Data)
  --bin-rel REL             installed exe, relative to the guest USERPROFILE
                            (default .gbot\bin\gbot.exe)
  --staging-bin PATH        build artifact whose MD5 the installed exe must
                            match; '' disables the check
                            (default build/staging/homebin/gbot.exe)
  --result-timeout SEC      wait for the guest verdict (default 420)
  --health-timeout SEC      wait for the restarted daemon (default 120)
  --dry-run                 preflight only: validate inputs, probe the guest
                            daemon, print the plan; write and trigger nothing
  -h, --help                this text
EOF
}

die() { echo "update-guest: $*" >&2; exit 1; }

GUEST="172.17.0.3"
PORT="8765"
SHARE="/home/yliu/apps/win11/data"
SHARE_UNC='\\host.lan\Data'
BIN_REL='.gbot\bin\gbot.exe'
STAGING_BIN="build/staging/homebin/gbot.exe"
RESULT_TIMEOUT=420
HEALTH_TIMEOUT=120
INSTALLER=""
DRY_RUN=0

while [[ $# -gt 0 ]]; do
    case "$1" in
        --guest)
            [[ $# -ge 2 ]] || die "$1 needs ADDR[:PORT]"
            GUEST="$2"
            PORT="8765"
            [[ "$2" == *:* ]] && GUEST="${2%:*}" PORT="${2##*:}"
            shift 2 ;;
        --share)        [[ $# -ge 2 ]] || die "$1 needs a path";   SHARE="$2"; shift 2 ;;
        --share-unc)    [[ $# -ge 2 ]] || die "$1 needs a path";   SHARE_UNC="$2"; shift 2 ;;
        --bin-rel)      [[ $# -ge 2 ]] || die "$1 needs a path";   BIN_REL="$2"; shift 2 ;;
        --staging-bin)  [[ $# -ge 2 ]] || die "$1 needs a path";   STAGING_BIN="$2"; shift 2 ;;
        --result-timeout) [[ $# -ge 2 ]] || die "$1 needs seconds"; RESULT_TIMEOUT="$2"; shift 2 ;;
        --health-timeout) [[ $# -ge 2 ]] || die "$1 needs seconds"; HEALTH_TIMEOUT="$2"; shift 2 ;;
        --dry-run)      DRY_RUN=1; shift ;;
        -h|--help)      usage; exit 0 ;;
        --)             shift; INSTALLER="${1:-}"; [[ $# -le 1 ]] || die "unexpected argument: $2"; break ;;
        -*)             die "unknown option: $1 (try --help)" ;;
        *)  [[ -z "$INSTALLER" ]] || die "unexpected argument: $1"
            INSTALLER="$1"; shift ;;
    esac
done
INSTALLER="${INSTALLER:-dist/gbot.exe}"

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

[ -f "$INSTALLER" ] || die "installer not found: $INSTALLER"
# Sanity: dist/gbot.exe doubles as the NSIS installer output — a stray raw
# build (observed: 3.2MB binary running '/S' as CLI args, NSIS-exit-2 lookalike)
# must not be shipped. The real installer is solid-LZMA ~150MB+.
INST_SIZE=$(stat -c%s "$INSTALLER")
[ "$INST_SIZE" -gt 50000000 ] || die "installer looks wrong (${INST_SIZE} bytes) — run 'make package-windows' first"
[ -d "$SHARE" ] || die "share dir not found: $SHARE"

INSTALLER_MD5="$(md5sum "$INSTALLER" | cut -d' ' -f1)"
BIN_MD5=""
if [ -n "$STAGING_BIN" ] && [ -f "$STAGING_BIN" ]; then
    BIN_MD5="$(md5sum "$STAGING_BIN" | cut -d' ' -f1)"
fi

echo "==> installer $INSTALLER (md5 $INSTALLER_MD5)"
echo "==> guest $GUEST:$PORT share $SHARE"

# --- probe the guest daemon's cua MCP endpoint --------------------------------
# Streamable HTTP: initialize hands back the session id in a response header.
# Done before anything is written: a dead daemon is the one precondition the
# rest of the run cannot recover from, and it costs nothing to learn early.
MCP_URL="http://$GUEST:$PORT/cua"
INIT_RESPONSE="$(
    curl -s --noproxy '*' -m 30 -X POST "$MCP_URL" \
        -H 'Content-Type: application/json' \
        -H 'Accept: application/json, text/event-stream' \
        -d '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"update-guest","version":"1"}}}' \
        -D /dev/stdout || true
)"
SESSION="$(printf '%s' "$INIT_RESPONSE" | tr -d '\r' | awk 'tolower($1)=="mcp-session-id:"{print $2}')"
[ -n "$SESSION" ] || die "cua MCP initialize failed — is the guest daemon alive on $GUEST:$PORT?"
echo "==> guest daemon reachable (${SESSION:0:8}…)"

if [ "$DRY_RUN" = 1 ]; then
    cat <<EOF
==> plan
  share:   cp $SCRIPT_DIR/gb-update.ps1, $INSTALLER -> $SHARE/gb-update.exe (md5-verified)
  trigger: cmd /c powershell -NoProfile -ExecutionPolicy Bypass -File $SHARE_UNC\\gb-update.ps1 \\
             -Installer $SHARE_UNC\\gb-update.exe -InstallerMd5 $INSTALLER_MD5 \\
             -BinRel $BIN_REL -BinMd5 ${BIN_MD5:-<none, check skipped>}
  guest:   copy -> verify-installer -> kill gbot.exe -> install /S -> verify-bin
           -> launch -> health (8765, 8766); verdict written to $SHARE/gb-update-result.json
  host:    wait for the verdict (<= ${RESULT_TIMEOUT}s), then daemon health on $GUEST:$PORT (<= ${HEALTH_TIMEOUT}s)
==> dry run: nothing written, nothing triggered
EOF
    exit 0
fi

# --- arm the share -----------------------------------------------------------
# The payload script is rewritten every run so the guest can never run a
# stale copy; the verdict files are cleared so a leftover can't pass for
# this run's result. Per-run values (paths, MD5s) ride the command line, so
# the .ps1 is the only guest-side file besides the installer itself.
cp -f "$SCRIPT_DIR/gb-update.ps1" "$SHARE/"
rm -f "$SHARE/gb-update-result.json" "$SHARE/gb-update-status.txt"
cp -f "$INSTALLER" "$SHARE/gb-update.exe"
SHARE_MD5="$(md5sum "$SHARE/gb-update.exe" | cut -d' ' -f1)"
[ "$SHARE_MD5" = "$INSTALLER_MD5" ] || die "share copy md5 mismatch: $SHARE_MD5"
echo "==> share armed (installer + payload)"

# --- trigger through the guest daemon's cua MCP endpoint ----------------------
# The payload rides cmd /c + powershell -File straight off the share: no
# ShellExecute (which would raise the Open-File zone warning for a dotted
# UNC path) and no typed keystrokes.
mcp() { # mcp <payload-json>
    curl -s --noproxy '*' -m 30 -X POST "$MCP_URL" \
        -H 'Content-Type: application/json' \
        -H 'Accept: application/json, text/event-stream' \
        -H "Mcp-Session-Id: $SESSION" \
        -d "$1"
}
mcp '{"jsonrpc":"2.0","method":"notifications/initialized"}' > /dev/null
TRIGGER_PAYLOAD="$(python3 - "$SHARE_UNC" "$INSTALLER_MD5" "$BIN_REL" "$BIN_MD5" <<'PY'
import json, sys
unc, installer_md5, bin_rel, bin_md5 = sys.argv[1:5]
args = ["/c", "powershell", "-NoProfile", "-ExecutionPolicy", "Bypass",
        "-File", unc + "\\gb-update.ps1",
        "-Installer", unc + "\\gb-update.exe",
        "-InstallerMd5", installer_md5,
        "-BinRel", bin_rel]
if bin_md5:
    # An empty -BinMd5 pair must be omitted, not sent empty: merged command
    # lines can drop the empty token and leave -BinMd5 valueless, which kills
    # powershell -File before the payload ever writes a verdict.
    args += ["-BinMd5", bin_md5]
print(json.dumps({"jsonrpc": "2.0", "id": 2, "method": "tools/call", "params": {
    "name": "start_app", "arguments": {"name": "cmd", "additional_arguments": args, "expect_window": False}}}))
PY
)"
TRIGGER="$(mcp "$TRIGGER_PAYLOAD")"
echo "$TRIGGER" | grep -q '"error"' && die "start_app trigger rejected: $TRIGGER"
echo "==> payload triggered: $TRIGGER"

# --- wait for the guest verdict ----------------------------------------------
# The trigger response only proves the launch was accepted; the verdict file
# is the contract — the payload always writes it, ok or not. The poll waits
# for the ok field itself, not mere file existence: catching the file
# mid-write reads a truncated verdict and would misreport a success as a
# failure (2026-12-14, happened on the third real run).
echo "==> waiting for gb-update-result.json (up to ${RESULT_TIMEOUT}s)"
START=$SECONDS
VERDICT_OK=""
while [ $((SECONDS - START)) -lt "$RESULT_TIMEOUT" ]; do
    if [ -f "$SHARE/gb-update-result.json" ] &&
       grep -q '"ok"' "$SHARE/gb-update-result.json" 2>/dev/null; then
        sleep 1 # let the writer finish the closing lines before we read it all
        VERDICT_OK="$(grep -c '"ok":  *true' "$SHARE/gb-update-result.json" || true)"
        break
    fi
    sleep 2
done
if [ -z "$VERDICT_OK" ]; then
    echo "---- gb-update-status.txt ----" >&2
    cat "$SHARE/gb-update-status.txt" >&2 || true
    die "no verdict within ${RESULT_TIMEOUT}s — see status log above"
fi
echo "---- gb-update-status.txt ----"
cat "$SHARE/gb-update-status.txt"
echo "---- verdict ----"
cat "$SHARE/gb-update-result.json"
[ "$VERDICT_OK" -ge 1 ] || die "guest payload reported failure"

# --- confirm the restarted daemon answers from this side --------------------
# Probe both well-known ports: the payload's health stage accepts whichever
# answers first, and the daemon may land on 8766 when 8765 lingers.
ALT_PORT=$([ "$PORT" = "8765" ] && echo 8766 || echo 8765)
echo "==> waiting for daemon health on $GUEST:$PORT/$ALT_PORT (up to ${HEALTH_TIMEOUT}s)"
START=$SECONDS
CODE=""
ANSWERED=""
while [ $((SECONDS - START)) -lt "$HEALTH_TIMEOUT" ]; do
    for HP in "$PORT" "$ALT_PORT"; do
        CODE="$(curl -s --noproxy '*' -m 5 -o /dev/null -w '%{http_code}' \
            "http://$GUEST:$HP/" || true)"
        if [ "$CODE" = "200" ]; then ANSWERED="$HP"; break; fi
    done
    [ -n "$ANSWERED" ] && break
    sleep 3
done
[ -n "$ANSWERED" ] || die "daemon did not answer on $GUEST:$PORT/$ALT_PORT within ${HEALTH_TIMEOUT}s"

echo "==> OK: guest GBot updated and healthy ($GUEST:$ANSWERED)"
