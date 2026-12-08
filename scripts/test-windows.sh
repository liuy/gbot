#!/usr/bin/env bash
# gbot-cua Windows test loop, host side (plan D14/0.2).
#
# Cross-compiles the windows-only engine test allowlist here (the guest needs
# no Go toolchain), stages the binaries plus a per-run job.cmd on the win11
# Samba share, drops the run pointer, and polls for the guest runner's
# job.done. The guest side is scripts/win-guest-runner (plan 0.1).
#
# Env:
#   CUA_SHARE       host path of the Samba share      (default ~/apps/win11/data)
#   CUA_RUN_TIMEOUT wait for run/<ts>/job.done        (default 15m; 20s for probes)
#   CUA_ALLOW_SKIP  =1 tolerates skipped tests        (spike runs; strict from G1)
#   CUA_TEST_FLAGS  extra -test.* flags for every exe (e.g. "-test.run TestSpike")
set -euo pipefail

repo=$(git rev-parse --show-toplevel)
cd "$repo"
share=${CUA_SHARE:-$HOME/apps/win11/data}
run_dir=${CUA_RUN_DIR:-$share/cua/run}
allow_skip=${CUA_ALLOW_SKIP:-0}
extra_flags=${CUA_TEST_FLAGS:-}

# The allowlist is fixed by the plan (D14, C1a) — never parameterized. An
# entry may carry -test.* flags after the package; they narrow that one exe's
# guest run. pkg/tool/repl is its live cua rows only (TestCuaLive_*): the
# rest of the suite already runs under `make test`, and its apps-harness rows
# read plugins/apps/repls/harness.js relative to the package dir, which
# job.cmd's run directory does not have.
win_pkgs=(
	pkg/cua/engine/backend
	pkg/cua/engine/uia
	pkg/cua/engine/win32
	pkg/cua/engine/capture
	pkg/cua/engine/input
	pkg/cua/engine/launch
	"pkg/tool/repl -test.run=TestCuaLive"
)

run_timeout=${CUA_RUN_TIMEOUT:-15m}
case ${run_timeout} in
	*m) cap=$(( ${run_timeout%m} * 60 )) ;;
	*s) cap=$(( ${run_timeout%s} )) ;;
	*) cap=${run_timeout} ;;
esac

# Packages whose windows files are not created yet (Phase 1/2) are reported
# absent instead of failing the build.
pkg_has_tests() {
	local n
	n=$(GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go list -f '{{len .TestGoFiles}}{{len .XTestGoFiles}}' "./$1" 2>/dev/null) || return 1
	[ "$n" != "00" ]
}

ts=$(date +%Y%m%d-%H%M%S)
run="$run_dir/$ts"
mkdir -p "$run/bin" "$run/log" "$run/out"
mkdir -p "$share/cua/runner" dist
cp -f "$repo"/scripts/win-guest-runner/* "$share/cua/runner/"

echo "== test-windows $ts (cap ${cap}s, allow_skip=$allow_skip) =="

built=()
declare -A run_flags=()
for entry in "${win_pkgs[@]}"; do
	read -r pkg flags <<< "$entry"
	name=${pkg//\//_}
	if ! pkg_has_tests "$pkg"; then
		echo "$pkg: absent (windows test files not created yet)"
		continue
	fi
	echo "$pkg: cross-compiling"
	if ! GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go test -c -cover -covermode=count \
		-coverpkg=./pkg/cua/engine/... -o "$run/bin/$name.test.exe" "./$pkg" \
		> "$run/build-$name.log" 2>&1; then
		echo "$pkg: BUILD FAILED"
		tail -20 "$run/build-$name.log"
		exit 1
	fi
	built+=("$name")
	run_flags["$name"]=$flags
done

echo "testapp: cross-compiling"
# Per-run unique name (testapp-<ts>.exe): a run that died mid-execution
# leaves a stale SMB handle on the binary, and every guest test locates the
# fixture by the testapp-*.exe prefix next to its own test binary.
GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build \
	-o "$run/bin/testapp-$ts.exe" ./pkg/cua/engine/internal/testapp \
	> "$run/build-testapp.log" 2>&1 || { tail -20 "$run/build-testapp.log"; exit 1; }

# job.cmd runs entirely inside its own run directory (%~dp0), so a stale
# job.done from an earlier run can never satisfy this run's poll.
job="$run/job.cmd"
: > "$job"
printf '@echo off\r\n' >> "$job"
printf 'cd /d %%~dp0\r\n' >> "$job"
printf 'powershell -NoProfile -Command "Get-Process -Name %s -ErrorAction SilentlyContinue | Stop-Process -Force" >nul 2>&1\r\n' "'testapp*'" >> "$job"
# 300s per exe: TestCuaLive_LatencyAB sizes its 45s sample bound against
# "the binary's 5-minute timeout" (6x under), so the recipe must hand it
# exactly that budget — 120s is a quarter of what the suite is written for.
for name in "${built[@]}"; do
	printf 'bin\\%s.test.exe %s %s -test.coverprofile=out\\%s.out -test.timeout 300s -test.v > log\\%s.log 2>&1\r\n' \
		"$name" "${run_flags[$name]}" "$extra_flags" "$name" "$name" >> "$job"
	printf 'echo %%ERRORLEVEL%% >> exit.txt\r\n' >> "$job"
done
printf 'echo done > job.done\r\n' >> "$job"

printf '%s\n' "$ts" > "$run_dir/job.cmd.staged"
mv -f "$run_dir/job.cmd.staged" "$run_dir/job.cmd"
echo "pointer dropped; polling every 5 s (share: $run_dir)"

elapsed=0
while [ "$elapsed" -lt "$cap" ]; do
	if [ -f "$run/job.done" ]; then break; fi
	sleep 5
	elapsed=$((elapsed + 5))
done
if [ ! -f "$run/job.done" ]; then
	echo "TIMEOUT after ${cap}s — guest runner did not finish; log tails:"
	tail -15 "$run"/log/*.log 2>/dev/null || echo "(no logs produced)"
	exit 1
fi

# exit.txt holds one %ERRORLEVEL% per exe, in job.cmd order.
fail=0
skips_total=0
[ -f "$run/exit.txt" ] || { echo "exit.txt missing"; exit 1; }
i=0
while IFS= read -r code; do
	# cmd's "echo %ERRORLEVEL% >> exit.txt" terminates lines with CRLF.
	code=${code%$'\r'}
	name=${built[$i]:-unknown}
	[ "$code" = "0" ] || { echo "$name: FAIL (exit $code)"; fail=1; }
	skipped=$(grep -c '^--- SKIP:' "$run/log/$name.log" 2>/dev/null) || skipped=0
	echo "$name: $([ "$code" = "0" ] && echo ok || echo FAIL), skipped=$skipped"
	skips_total=$((skips_total + skipped))
	i=$((i + 1))
done < "$run/exit.txt"

mkdir -p "dist/test-windows-$ts"
cp -rf "$run"/log/*.log "dist/test-windows-$ts/"

# Spike findings (plan 0.4) are t.Logf sections; split them into their own
# files for the spec record.
for logf in "$run"/log/*.log; do
	[ -f "$logf" ] || continue
	grep -q '^=== RUN   TestSpike' "$logf" 2>/dev/null || continue
	awk '
		/^=== RUN   TestSpike/ { if (out) close(out); out="dist/spike-" substr($3,10) ".log"; print > out; next }
		/^=== RUN/             { if (out) { close(out); out="" } next }
		/^--- (PASS|FAIL|SKIP)/ && out { print > out; close(out); out=""; next }
		out { print > out }
	' "$logf"
done

# One merged profile: truncate any stale file from a previous run, keep the
# first binary's mode: header, strip the rest.
first=1
: > dist/coverage-windows.out
for prof in "$run"/out/*.out; do
	[ -f "$prof" ] || continue
	if [ "$first" = "1" ]; then
		cat "$prof" >> dist/coverage-windows.out
		first=0
	else
		grep -v '^mode: ' "$prof" >> dist/coverage-windows.out || true
	fi
done
if [ "$first" = "1" ]; then
	echo "no coverage profiles found in $run/out"
	exit 1
fi

go tool cover -func dist/coverage-windows.out > /tmp/cua-cover-func.txt 2>/dev/null || {
	echo "coverage merge produced an unreadable profile"
	exit 1
}

echo "== per-package coverage (mean of function percentages) =="
awk -F'\t' 'NF==3 {
		dir=$1; sub(/\/[^\/]+$/, "", dir);
		pct=$3; sub(/%/, "", pct);
		sum[dir]+=pct; n[dir]++;
		if (pct+0 < 100) low[dir]=low[dir]" "$2;
		tsum+=pct; tn++;
	}
	END {
		for (d in sum) printf "%6.1f%%  %-58s%s\n", sum[d]/n[d], d, (low[d] != "" ? "  <100%:" low[d] : "");
		if (tn) printf "windows-only aggregate: %.1f%% over %d functions\n", tsum/tn, tn;
	}' /tmp/cua-cover-func.txt

if [ "$fail" != "0" ]; then exit 1; fi
if [ "$skips_total" != "0" ] && [ "$allow_skip" != "1" ]; then
	echo "SKIPPED TESTS present (skipped=$skips_total) — set CUA_ALLOW_SKIP=1 for spike runs (strict from G1)"
	exit 1
fi
echo "test-windows: ok"
