#!/bin/sh
# End to end test of the keyboard and mouse path with no hardware.
#
#   websocket client -> neokvmd /keys/ws -> TCP -> keysbridge -> pty -> keys_sim
#
# Builds keys_sim, keysbridge, keysctl, neokvmd and the harness for this
# host into a temp dir (never into dist/), runs the cases on 127.0.0.1 with
# free ports, stops every process it started and exits 0 only when every
# case passes. One line per case, PASS or FAIL with the reason.
#
# Environment.
#   E2E_ONLY=3,8    run only these case numbers
#   E2E_KEEP=1      keep the temp dir (logs) even when every case passes
#   TMPDIR          where the temp dir is made
set -u

root=$(cd "$(dirname "$0")/../.." && pwd)
work=$(mktemp -d "${TMPDIR:-/tmp}/neokvm-e2e.XXXXXX") || exit 1
bin="$work/bin"
mkdir -p "$bin"

harness_pid=
cleanup() {
	if [ -n "$harness_pid" ]; then
		kill "$harness_pid" 2>/dev/null
		wait "$harness_pid" 2>/dev/null
	fi
}
trap cleanup EXIT
trap 'exit 1' INT TERM HUP

build_log="$work/build.log"
fail_build() {
	echo "FAIL build: $1 (log $build_log)"
	tail -20 "$build_log"
	exit 1
}

cd "$root" || exit 1
make -s -C firmware/keys/test OUT="$bin/sim" sim >>"$build_log" 2>&1 || fail_build "keys_sim"
go build -o "$bin/keysbridge" ./cmd/keysbridge >>"$build_log" 2>&1 || fail_build "keysbridge"
go build -o "$bin/e2e" ./test/e2e >>"$build_log" 2>&1 || fail_build "harness"

keysctl=
if go build -o "$bin/keysctl" ./cmd/keysctl >>"$build_log" 2>&1; then
	keysctl="$bin/keysctl"
else
	echo "NOTE keysctl did not build, the sanity case is skipped (log $build_log)"
fi

server=
if go build -o "$bin/neokvmd" ./cmd/neokvmd >>"$build_log" 2>&1; then
	server="$bin/neokvmd"
else
	echo "NOTE neokvmd did not build, cases 1 to 15 cannot run (log $build_log)"
	tail -10 "$build_log"
fi

"$bin/e2e" --sim "$bin/sim/keys_sim" --bridge "$bin/keysbridge" --keysctl "$keysctl" \
	--server "$server" --work "$work/run" --only "${E2E_ONLY:-}" &
harness_pid=$!
wait "$harness_pid"
status=$?
harness_pid=

if [ "$status" -eq 0 ] && [ "${E2E_KEEP:-0}" != 1 ]; then
	rm -rf "$work"
else
	echo "logs kept in $work"
fi
exit "$status"
