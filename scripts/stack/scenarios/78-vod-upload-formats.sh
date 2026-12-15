#!/usr/bin/env bash
# stack-scenario: default
# tenant: qa
# concurrency: parallel heavy
# services: bridge commodore edge foghorn livepeer
# staging: safe
# Requires container ingestion and complete recordings on both edges.
. "$(dirname "$0")/../lib.sh"
need ffmpeg ffprobe jq curl python3 || finish

ready_or_failed() {
  local state
  state=$(vod_status "$1")
  [ "$state" = READY ] && return 0
  [ "$state" = FAILED ] && return 2
  return 1
}
source_owned() {
  local database=$1 hash=$2
  [ -n "$(pg "$database" "SELECT 1 FROM foghorn.artifacts WHERE tenant_id='$STACK_TENANT_ID' AND artifact_hash='$hash' AND NOT federated_pointer")" ]
}
metadata_matches() {
  local database=$FOGHORN_A_DB raw subtitles=${2:-false}
  source_owned "$database" "$1" || database=$FOGHORN_B_DB
  raw=$(pg "$database" "SELECT tracks::text FROM foghorn.artifacts WHERE tenant_id='$STACK_TENANT_ID' AND artifact_hash='$1'") || return 1
  echo "$raw" | jq -e --argjson subtitles "$subtitles" '
    [.[] | {codec:(.codec|ascii_downcase),type:(.track_type // .trackType // .type),channels:(.channels // .audio_channels // 0)}] as $tracks |
    any($tracks[]; .codec=="h264") and
    any($tracks[]; .codec=="aac" and .channels==6) and
    (if $subtitles then any($tracks[]; .codec=="subtitle") else true end)' >/dev/null
}
full_six() { full_length "$1" "$2" 6 1; }
# The stored VOD plays only the given resolution: a retained source and no encoded rung.
only_resolution() {
  local spans
  spans=$(variant_spans "$2" "$3") || return 1
  [ "$(echo "$spans" | awk '{ print $1 }' | sort -u)" = "$1" ]
}

hls_audio_matches() {
  local url
  url=$(location_at "$1" "$2")
  [ -n "$url" ] || return 1
  ffprobe -v error -select_streams a -show_entries stream=codec_name,channels -of json "$url" |
    jq -e '.streams | length > 0 and all(.[]; .codec_name=="aac" and .channels==6)' >/dev/null
}
subtitles_play() {
  local url
  url=$(location_at "$2" "$3")
  [ -n "$url" ] || return 1
  python3 - "$url" "$1" <<'PYVTT'
from decimal import Decimal
import json, subprocess, sys, urllib.parse, urllib.request
url = urllib.parse.urlsplit(sys.argv[1])
# An edge may serve Mist's HTTP output under a path prefix (/view/hls/...); its other outputs share it.
prefix, marker, rest = url.path.partition('/hls/')
assert marker, url.path
stream = rest.split('/')[0]
assert stream, url.path
vtt = urllib.parse.urlunsplit((url.scheme, url.netloc, prefix + '/' + stream + '.vtt', url.query, ''))
with urllib.request.urlopen(vtt, timeout=30) as response:
    assert response.headers.get_content_type() == 'text/vtt', response.headers
    body = response.read().decode()
assert body.startswith('WEBVTT') and 'stack subtitle cue' in body, body
# Mist may shift every track alike (container priming, Matroska CodecDelay), so the cue must keep
# its offset from the first video frame and its duration, not the uploaded file's absolute clock.
def packets(kind):
    probe = json.loads(subprocess.check_output(['ffprobe', '-v', 'error', '-select_streams', kind,
        '-show_entries', 'packet=pts_time,duration_time,size', '-of', 'json', sys.argv[2]], timeout=10))
    return probe['packets']
cue = next(packet for packet in packets('s') if int(packet['size']) > 2)
source_offset = int((Decimal(cue['pts_time']) - min(Decimal(p['pts_time']) for p in packets('v'))) * 1000)
duration = int(Decimal(cue['duration_time']) * 1000)
info_url = urllib.parse.urlunsplit((url.scheme, url.netloc, prefix + '/json_' + stream + '.js', url.query, ''))
with urllib.request.urlopen(info_url, timeout=30) as response:
    tracks = json.loads(response.read().decode())['meta']['tracks']
video_first = min(t['firstms'] for t in tracks.values() if t.get('type') == 'video')
def ms(stamp):
    h, m, s = stamp.split(':')
    return int(h) * 3600000 + int(m) * 60000 + int(Decimal(s) * 1000)
served = next(line for line in body.splitlines() if '-->' in line)
served_start, served_end = (ms(part.strip()) for part in served.split('-->'))
assert abs((served_start - video_first) - source_offset) <= 1, (served, video_first, source_offset)
assert served_end - served_start == duration, (served, duration)
PYVTT
}


work="$STACK_STATE_DIR/upload-formats"
mkdir -p "$work"
# Cover retained tx3g/UTF8 subtitles and AC3-to-AAC surround as well as container framing.
printf '1\n00:00:00,500 --> 00:00:02,000\nstack subtitle cue\n' > "$work/cue.srt"
ffmpeg -v error -y -f lavfi -i 'testsrc2=size=960x540:rate=10:duration=6' \
  -f lavfi -i 'anullsrc=channel_layout=5.1:sample_rate=48000' -i "$work/cue.srt" -t 6 \
  -c:v libx264 -preset ultrafast -pix_fmt yuv420p -g 10 -bf 0 \
  -map 0:v -map 1:a -map 2:s -c:a aac -b:a 384k -c:s mov_text "$work/h264-surround.mp4" || { fail 'render H264 surround'; finish; }
ffmpeg -v error -y -i "$work/h264-surround.mp4" -c copy -c:s srt "$work/surround.mkv" || { fail 'render surround MKV'; finish; }
ffmpeg -v error -y -i "$work/h264-surround.mp4" -map 0:v -map 0:a -c copy -f mpegts "$work/surround.ts" || { fail 'render TS surround'; finish; }
ffmpeg -v error -y -i "$work/h264-surround.mp4" -map 0:v -map 0:a -c:v copy -c:a ac3 -b:a 384k -f mpegts "$work/surround-ac3.ts" || { fail 'render AC3 TS surround'; finish; }
python3 - "$work/surround.ts" "$work/surround.m2ts" <<'PY'
from pathlib import Path
import sys
raw=Path(sys.argv[1]).read_bytes()
assert len(raw)%188==0
Path(sys.argv[2]).write_bytes(b''.join(b'\x47\x10\x00\x10'+raw[offset:offset+188] for offset in range(0,len(raw),188)))
PY

python3 - "$work/surround.ts" "$work/surround.mts" <<'PYMTS'
from pathlib import Path
import sys
raw=Path(sys.argv[1]).read_bytes()
assert len(raw)%188==0
Path(sys.argv[2]).write_bytes(b''.join(b'\0\0\0\0'+raw[offset:offset+188] for offset in range(0,len(raw),188)))
PYMTS

# Some hardware encoders (Livepeer orchestrators among them) write an SPS without the VUI reorder
# restriction, so Matroska input must infer the level's DPB capacity as the reorder bound. A
# source below every ladder rung is stored as uploaded, so the stored VOD keeps that SPS too.
ffmpeg -v error -y -f lavfi -i 'testsrc2=size=320x180:rate=10:duration=6' -c:v libx264 -preset ultrafast \
  -pix_fmt yuv420p -g 10 -bf 0 -b:v 300k -f h264 "$work/restricted.h264" || { fail 'render 180p H264'; finish; }
python3 - "$work/restricted.h264" "$work/unrestricted.h264" <<'PYSPS' || { fail 'strip the SPS reorder restriction'; finish; }
from pathlib import Path
import sys
class Bits:
    def __init__(self, data):
        self.data, self.pos = data, 0
    def u(self, n):
        value = 0
        for _ in range(n):
            value = value << 1 | (self.data[self.pos >> 3] >> (7 - (self.pos & 7))) & 1
            self.pos += 1
        return value
    def ue(self):
        zeros = 0
        while not self.u(1):
            zeros += 1
        return (1 << zeros) - 1 + self.u(zeros)
def unescape(nal):
    out, zeros = bytearray(), 0
    for byte in nal:
        if zeros >= 2 and byte == 3:
            zeros = 0
            continue
        out.append(byte)
        zeros = zeros + 1 if byte == 0 else 0
    return bytes(out)
def escape(rbsp):
    out, zeros = bytearray(), 0
    for byte in rbsp:
        if zeros >= 2 and byte <= 3:
            out.append(3)
            zeros = 0
        out.append(byte)
        zeros = zeros + 1 if byte == 0 else 0
    return bytes(out)
def strip(nal):
    # Walk the SPS (H.264 7.3.2.1.1, E.1.1) to bitstream_restriction_flag, the last VUI field.
    rbsp = unescape(nal)
    r = Bits(rbsp)
    r.u(8)
    profile = r.u(8)
    r.u(16)
    r.ue()
    if profile in (100, 110, 122, 244, 44, 83, 86, 118, 128, 138, 139, 134, 135):
        if r.ue() == 3:
            r.u(1)
        r.ue(); r.ue(); r.u(1)
        assert not r.u(1), 'scaling matrices are not supported'
    r.ue()
    poc = r.ue()
    if poc == 0:
        r.ue()
    elif poc == 1:
        r.u(1); r.ue(); r.ue()
        for _ in range(r.ue()):
            r.ue()
    r.ue(); r.u(1); r.ue(); r.ue()
    if not r.u(1):
        r.u(1)
    r.u(1)
    if r.u(1):
        r.ue(); r.ue(); r.ue(); r.ue()
    assert r.u(1), 'x264 writes a VUI'
    if r.u(1) and r.u(8) == 255:
        r.u(32)
    if r.u(1):
        r.u(1)
    if r.u(1):
        r.u(4)
        if r.u(1):
            r.u(24)
    if r.u(1):
        r.ue(); r.ue()
    if r.u(1):
        r.u(65)
    assert not r.u(1) and not r.u(1), 'HRD parameters are not supported'
    r.u(1)
    assert r.u(1), 'x264 writes a reorder restriction'
    bits = ''.join(format(byte, '08b') for byte in rbsp)[:r.pos - 1] + '01'
    bits += '0' * (-len(bits) % 8)
    return escape(int(bits, 2).to_bytes(len(bits) // 8, 'big'))
parts = Path(sys.argv[1]).read_bytes().split(b'\x00\x00\x01')
stripped = 0
for i, part in enumerate(parts):
    if part and part[0] & 0x1f == 7:
        nal = part.rstrip(b'\x00')
        parts[i] = strip(nal) + part[len(nal):]
        stripped += 1
assert stripped, 'no SPS found'
Path(sys.argv[2]).write_bytes(b'\x00\x00\x01'.join(parts))
PYSPS
ffmpeg -v error -y -framerate 10 -f h264 -i "$work/unrestricted.h264" \
  -f lavfi -i 'anullsrc=channel_layout=5.1:sample_rate=48000' -i "$work/cue.srt" -t 6 \
  -map 0:v -map 1:a -map 2:s -c:v copy -c:a aac -b:a 384k -c:s srt "$work/unrestricted-sps.mkv" || { fail 'render unrestricted SPS MKV'; finish; }
# A source exactly at the 360p rung, inside its bitrate band, retains that rung and every larger
# rung is inhibited, so no rung is encoded and the stored VOD must keep the source as its video.
ffmpeg -v error -y -f lavfi -i 'testsrc2=size=640x360:rate=10:duration=6' \
  -f lavfi -i 'anullsrc=channel_layout=5.1:sample_rate=48000' -i "$work/cue.srt" -t 6 \
  -c:v libx264 -preset ultrafast -pix_fmt yuv420p -g 10 -bf 0 -b:v 750k -maxrate 750k -bufsize 750k \
  -map 0:v -map 1:a -map 2:s -c:a aac -b:a 384k -c:s srt "$work/rung-360p.mkv" || { fail 'render 360p rung MKV'; finish; }

for fixture in h264-surround.mp4 surround.mkv unrestricted-sps.mkv rung-360p.mkv surround.ts surround.m2ts surround.mts surround-ac3.ts; do
  mime=video/mp4
  case "$fixture" in
    *.mkv) mime=video/x-matroska ;;
    *.ts | *.m2ts | *.mts) mime=video/mp2t ;;
  esac
  options=$(jq -cn --arg mime "$mime" '{keepOriginal:false,transcodeLadder:"standard",contentType:$mime}')
  result=$(upload_vod "$work/$fixture" "stack upload format $fixture" "$options")
  id=$(echo "$result" | jq -r '.id // empty')
  hash=$(echo "$result" | jq -r '.artifactHash // empty')
  playback=$(echo "$result" | jq -r '.playbackId // empty')
  [ -n "$id" ] || { fail "upload $fixture: $result"; continue; }
  subtitles=false
  case "$fixture" in h264-surround.mp4 | *.mkv) subtitles=true ;; esac
  if eventually 900 "$fixture becomes READY" ready_or_failed "$id"; then
    check "$fixture preserves requested tracks" metadata_matches "$hash" "$subtitles"
    every_replica "$fixture plays through both cells" "$playback" media_at
    every_replica "$fixture retains its full duration" "$playback" full_six
    if [ "$subtitles" = true ]; then
      every_replica "$fixture serves stored subtitles through WebVTT" "$playback" subtitles_play "$work/$fixture"
    fi
    if [ "$fixture" = rung-360p.mkv ]; then
      every_replica 'a source at the 360p rung is stored as its own 360p rendition' "$playback" only_resolution 640x360
    fi
    if [ "$fixture" = surround-ac3.ts ]; then
      every_replica 'AC3 becomes six-channel AAC in HLS' "$playback" hls_audio_matches
    fi
  fi
  deleted=$(gql 'mutation($id:ID!){deleteVodAsset(id:$id){__typename ... on DeleteSuccess{success}}}' "$(jq -cn --arg id "$id" '{id:$id}')")
  check "$fixture cleanup accepted" json_has "$deleted" '.data.deleteVodAsset.__typename=="DeleteSuccess" and .data.deleteVodAsset.success'
done
before=$(pg commodore "SELECT count(*) FROM commodore.vod_assets WHERE tenant_id='$STACK_TENANT_ID' AND title='stack invalid upload format'")
refused=$(gql 'mutation{createVodUpload(input:{filename:"video.xyz",sizeBytes:1024,contentType:"video/mp4",title:"stack invalid upload format"}){__typename ... on ValidationError{field}}}')
check 'unknown upload extension is refused before creating a row' json_has "$refused" '.data.createVodUpload.__typename=="ValidationError" and .data.createVodUpload.field=="filename"'
after=$(pg commodore "SELECT count(*) FROM commodore.vod_assets WHERE tenant_id='$STACK_TENANT_ID' AND title='stack invalid upload format'")
check 'refused file creates no VOD catalog row' sh -c '[ -n "$1" ] && [ -n "$2" ] && [ "$1" = "$2" ]' sh "$before" "$after"
refused_import=$(gql 'mutation{importVodAsset(input:{url:"https://example.com/video.xyz",title:"stack invalid import format"}){__typename ... on ValidationError{field}}}')
check 'unknown import extension is refused before fetching or creating a row' json_has "$refused_import" '.data.importVodAsset.__typename=="ValidationError"'
check 'refused import creates no VOD catalog row' test "$(pg commodore "SELECT count(*) FROM commodore.vod_assets WHERE tenant_id='$STACK_TENANT_ID' AND title='stack invalid import format'")" = 0

finish
