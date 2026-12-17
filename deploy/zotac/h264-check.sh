#!/bin/sh
# Check of the H.264 encoder on the KVM host. Run there:  sh h264-check.sh
# It changes nothing: it reads the render device, encodes a few seconds of
# pictures to nowhere and removes its temporary files. It needs ffmpeg and
# vainfo. Each test prints pictures per second (more than the card's rate
# means it keeps up) and processor time per picture.
D=${RENDER:-/dev/dri/renderD128}
SRC=${SRC:-http://127.0.0.1:8081/stream}
T=$(mktemp -d) || exit 1
trap 'rm -rf "$T"' EXIT

echo "== access"
ls -l "$D" | awk '{print $1, $3, $4}'
if [ -r "$D" ] && [ -w "$D" ]; then
	echo "render device usable by $(id -un): yes"
else
	echo "render device usable by $(id -un): NO (groups: $(id -nG))"
fi

echo "== driver"
vainfo --display drm --device "$D" 2>&1 | grep -E 'Driver version|H264|JPEG|VideoProc|rror|ailed'

echo "== sample pictures"
count() { ffprobe -v error -f mjpeg -count_packets -show_entries stream=nb_read_packets -of csv=p=0 "$1" 2>/dev/null; }
ffmpeg -v error -nostdin -rw_timeout 3000000 -f mpjpeg -i "$SRC" -t 4 -c copy -f mjpeg "$T/s.mjpeg" 2>/dev/null
N=$(count "$T/s.mjpeg")
if [ "${N:-0}" -ge 30 ]; then
	echo "source: $N pictures from the capture card"
else
	ffmpeg -v error -nostdin -f lavfi -i testsrc2=size=1920x1080:rate=60 -vf noise=alls=6:allf=t \
		-frames:v 120 -c:v mjpeg -pix_fmt yuvj422p -q:v 5 -f mjpeg "$T/s.mjpeg"
	N=$(count "$T/s.mjpeg")
	echo "source: $N made-up pictures (no stream on $SRC)"
fi
echo "size: $(($(stat -c %s "$T/s.mjpeg") / N / 1000)) kB per picture, $(ffprobe -v error -f mjpeg -show_entries stream=width,height,pix_fmt -of csv=p=0 "$T/s.mjpeg")"

# run LABEL OUTFILE ARGS...: ARGS go around the input, split at the word IN.
run() {
	label=$1 out=$2
	shift 2
	pre="" post="" seen=0
	for a in "$@"; do
		if [ "$a" = IN ]; then seen=1; continue; fi
		if [ $seen = 0 ]; then pre="$pre $a"; else post="$post $a"; fi
	done
	# shellcheck disable=SC2086
	ffmpeg -hide_banner -nostdin -benchmark $pre -f mjpeg -framerate 60 -i "$T/s.mjpeg" $post -an "$out" >"$T/log" 2>&1
	rc=$?
	if [ $rc -ne 0 ]; then
		echo "$label: FAILED: $(grep -vE '^(frame=|bench:|\[out#|  )' "$T/log" | tail -1)"
		return
	fi
	line=$(grep -o 'bench: utime=[0-9.]*s stime=[0-9.]*s rtime=[0-9.]*s' "$T/log" | tail -1)
	size=""
	case $out in "$T"/*) size=", $(($(stat -c %s "$out") / N / 1000)) kB per picture" ;; esac
	echo "$line" | tr -d 's' | awk -v n="$N" -v l="$label" -v z="$size" -F'[= ]' \
		'{printf "%s: %.0f pictures per second, %.1f ms of processor per picture%s\n", l, n/$7, ($3+$5)*1000/n, z}'
}

ENC="-c:v h264_vaapi -async_depth 1 -bf 0 -profile:v constrained_baseline -sei 0"
echo "== tests"
run "1 JPEG decode in software" - IN -f null
run "2 software decode + H.264 low power, fixed quality" "$T/a.h264" -vaapi_device "$D" IN \
	-vf format=nv12,hwupload $ENC -low_power 1 -rc_mode CQP -qp 26 -f h264
run "3 software decode + H.264 low power, fixed bitrate" "$T/b.h264" -vaapi_device "$D" IN \
	-vf format=nv12,hwupload $ENC -low_power 1 -rc_mode CBR -b:v 8M -maxrate 8M -f h264
run "4 software decode + H.264 normal encoder" "$T/c.h264" -vaapi_device "$D" IN \
	-vf format=nv12,hwupload $ENC -low_power 0 -rc_mode CQP -qp 26 -f h264
run "5 hardware decode + H.264 low power" "$T/d.h264" -hwaccel vaapi -hwaccel_device "$D" -hwaccel_output_format vaapi IN \
	-vf scale_vaapi=format=nv12 $ENC -low_power 1 -rc_mode CQP -qp 26 -f h264
run "6 JPEG again at lower quality in software" "$T/e.mjpeg" IN -c:v mjpeg -q:v 8 -f mjpeg
run "7 JPEG again at lower quality in hardware" "$T/f.mjpeg" -vaapi_device "$D" IN \
	-vf format=nv12,hwupload -c:v mjpeg_vaapi -global_quality 60 -f mjpeg
run "8 H.264 in software (x264 ultrafast)" "$T/g.h264" IN \
	-c:v libx264 -preset ultrafast -tune zerolatency -pix_fmt yuv420p -crf 26 -f h264
