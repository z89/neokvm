#!/bin/sh
# Runs the headless browser cases for the Keys and mouse tab.
# Usage: sh test/browser/run.sh
# BROWSER_TEST_DIR names the scratch directory for the browser profile, the
# test binary and the chromium log. Without it a new temporary directory is
# made and removed at the end. CHROMIUM names the browser binary.
# Exit status 0 only when every case passes.
set -u
cd "$(dirname "$0")/../.." || exit 2

own=0
dir=${BROWSER_TEST_DIR:-}
if [ -z "$dir" ]; then
	dir=$(mktemp -d "${TMPDIR:-/tmp}/neokvm-browser.XXXXXX") || exit 2
	own=1
fi
mkdir -p "$dir" || exit 2

go build -o "$dir/browsertest" ./test/browser || exit 2
"$dir/browsertest" -dir "$dir" -chromium "${CHROMIUM:-chromium}"
status=$?

if [ "$own" = 1 ]; then
	rm -rf "$dir"
else
	echo "chromium log: $dir/chromium.log"
fi
exit "$status"
