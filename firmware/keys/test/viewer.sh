#!/bin/sh
# Desk check viewer: shows every key and mouse event the keys board sends to
# this computer, and keeps those events away from the desktop.
#
#   sh viewer.sh           run for 10 minutes at most
#   sh viewer.sh 30m       run for 30 minutes at most
#   sh viewer.sh --check   only list what would be watched
#
# Stop it with Control + C.
#
# Safety. libinput's --grab with no --device takes every keyboard and mouse
# of the computer, and then no key reaches the terminal to stop it. So this
# script refuses to start unless it found the board, always names the
# board's devices one by one, and always ends by itself after the time limit.
set -eu

name="KVM keyboard and mouse"
limit=10m
check=0
case "${1:-}" in
  --check) check=1 ;;
  "") ;;
  *[!0-9smh]*|[!0-9]*) echo "viewer: bad time limit '$1', use a form such as 10m" >&2; exit 2 ;;
  *) limit=$1 ;;
esac

devs=""
n=0
for f in /sys/class/input/event*/device/name; do
  [ -r "$f" ] || continue
  case "$(cat "$f")" in
    *"$name"*)
      ev=${f#/sys/class/input/}
      devs="$devs --device /dev/input/${ev%%/*}"
      n=$((n + 1)) ;;
  esac
done

if [ "$n" -eq 0 ]; then
  echo "viewer: no '$name' device on this computer, nothing started" >&2
  exit 1
fi
echo "viewer: watching $n devices for at most $limit:$devs"
[ "$check" -eq 1 ] && exit 0
# shellcheck disable=SC2086
exec timeout "$limit" libinput debug-events --grab --show-keycodes $devs
