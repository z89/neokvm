#!/bin/sh
# Copy the built server to the KVM host, stop the old one, start the new one
# in this terminal. Run on the build machine:  sh deploy/zotac/push-run.sh [host]
# Stop the server with Control + C.
# BIN=path picks another build. PLAIN=1 starts it the old way, plain HTTP and
# no keys tab (for a build from before those flags existed).
# KEYS_ADDR=host:port is where keysbridge listens, as seen from the KVM host.
# H264=x264|vaapi|vaapi-swdec, H264_KBPS=n and H264_ARGS='ffmpeg arguments'
# are passed on as --h264, --h264-kbps and --h264-args when set.
# PASSWORD_FILE=path is the login password file on the KVM host, passed as
# --password-file (default $HOME/neokvm-password there, a relative path starts
# in the home directory). PASSWORD_FILE= starts the server with no login (for
# a build from before that flag existed).
set -eu

host=${1:-zotac}
root=$(cd "$(dirname "$0")/../.." && pwd)
bin=${BIN:-$root/dist/neokvmd}
keys=${KEYS_ADDR:-192.168.77.2:7000}
plain=${PLAIN:-0}
h264=${H264:-}
h264_kbps=${H264_KBPS:-}
h264_args=${H264_ARGS:-}
if [ -n "${PASSWORD_FILE+set}" ]; then password_set=1; else password_set=0; fi
password_file=${PASSWORD_FILE:-}
case $h264 in ''|off|x264|vaapi|vaapi-swdec) ;; *) echo "push-run: bad H264 $h264" >&2; exit 1 ;; esac
case $h264_kbps in *[!0-9]*) echo "push-run: bad H264_KBPS $h264_kbps" >&2; exit 1 ;; esac
[ -x "$bin" ] || { echo "push-run: $bin not found, build it first" >&2; exit 1; }
sum=$(sha256sum "$bin" | cut -d' ' -f1)

# One shared connection, so the password is asked once.
sock=${XDG_RUNTIME_DIR:-/tmp}/neokvm-push-$$
opts="-o ControlMaster=auto -o ControlPath=$sock -o ControlPersist=20"
trap 'ssh -o ControlPath="$sock" -O exit "$host" 2>/dev/null || true' EXIT

# shellcheck disable=SC2086
scp $opts "$bin" "$host:neokvmd.new"

remote=$(cat <<'EOF'
set -eu
got=$(sha256sum "$HOME/neokvmd.new" | cut -d' ' -f1)
if [ "$got" != "__SUM__" ]; then echo "push-run: copy is damaged, old server left alone" >&2; exit 1; fi
[ "__PASSWORD_SET__" = 1 ] || password_file=$HOME/neokvm-password
if [ -n "$password_file" ] && [ ! -f "$password_file" ]; then
  echo "push-run: password file $password_file not found, old server left alone. Make it on this host with" >&2
  printf '%s\n' "  (umask 077; stty -echo; printf 'password: '; IFS= read -r p; stty echo; echo; printf '%s\n' \"\$p\" > '$password_file')" >&2
  echo "push-run: or start with PASSWORD_FILE= for no login" >&2
  exit 1
fi
if [ -n "$password_file" ]; then
  if [ -n "$(find "$password_file" -perm /077)" ]; then
    echo "push-run: password file $password_file is open to group or others, old server left alone. Run chmod 600 on it" >&2
    exit 1
  fi
  if [ "$(tr -d '\r\n' < "$password_file" | wc -c)" -lt 8 ]; then
    echo "push-run: password file $password_file holds fewer than 8 characters, old server left alone. Make it again" >&2
    exit 1
  fi
fi
if pgrep -x neokvmd >/dev/null; then
  pkill -TERM -x neokvmd
  n=0
  while pgrep -x neokvmd >/dev/null; do
    n=$((n+1))
    if [ "$n" -gt 100 ]; then echo "push-run: old server did not stop, new file left as ~/neokvmd.new" >&2; exit 1; fi
    sleep 0.1
  done
  echo "push-run: old server stopped"
fi
chmod 755 "$HOME/neokvmd.new"
mv "$HOME/neokvmd.new" "$HOME/neokvmd"
addr=$(tailscale ip -4 | head -n1)
echo "push-run: starting $(echo "$got" | cut -c1-16)"
extra=""
if [ "__PLAIN__" != 1 ]; then
  # Names the page may be opened under, besides the address itself.
  short=$(hostname)
  extra="--keys-addr __KEYS__ --tls-dir $HOME/neokvm-tls --tls-name $short"
  fq=$(tailscale status --json --peers=false 2>/dev/null | sed -n 's/^ *"DNSName": *"\(.*\)\.",*$/\1/p' | head -n1)
  if [ -n "$fq" ]; then
    extra="$extra --tls-name $fq"
    [ "${fq%%.*}" = "$short" ] || extra="$extra --tls-name ${fq%%.*}"
  fi
fi
[ -z "__H264__" ] || extra="$extra --h264 __H264__"
[ -z "__H264_KBPS__" ] || extra="$extra --h264-kbps __H264_KBPS__"
# shellcheck disable=SC2086
exec "$HOME/neokvmd" $extra ${h264_args:+--h264-args "$h264_args"} ${password_file:+--password-file "$password_file"} --serial-hold --serial-log-dir "$HOME/neokvm-serial-logs" --serial-start-mark '\[ *\d+\.\d{6}\] Linux version \d' --serial-end-mark '\[ *\d+\.\d{6}\] reboot: (Power down|System halted)' --listen "$addr:8080"
EOF
)
remote=$(printf '%s' "$remote" | sed -e "s/__SUM__/$sum/" -e "s/__KEYS__/$keys/" -e "s/__PLAIN__/$plain/" \
  -e "s/__H264__/$h264/" -e "s/__H264_KBPS__/$h264_kbps/" -e "s/__PASSWORD_SET__/$password_set/")
# The ffmpeg arguments and the password file path hold characters sed would
# misread, so they go first as quoted assignments.
quoted=$(printf '%s' "$h264_args" | sed "s/'/'\\\\''/g")
quoted_pw=$(printf '%s' "$password_file" | sed "s/'/'\\\\''/g")
remote=$(printf "h264_args='%s'\npassword_file='%s'\n%s" "$quoted" "$quoted_pw" "$remote")

# shellcheck disable=SC2086
ssh -t $opts "$host" "$remote"
