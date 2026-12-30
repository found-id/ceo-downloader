#!/usr/bin/env bash
# End-to-end test against a slow local server: parallel, pause, no duplicates, hard kill, offline, import.
set -u
cd "$(dirname "$0")"; T=$(mktemp -d); W=$(cygpath -m "$T")
go build -o "$T/app/ceo.exe" . && cp bin/aria2c.exe "$T/app/" && go build -o "$T/srv.exe" ./testserver || exit 1
"$T/srv.exe" "$W/src.bin" 127.0.0.1:6901 & SRV=$!
export CEO_DATA="$W/data" CEO_PORT=6902
run(){ "$T/app/ceo.exe" --background & APP=$!; sleep 2; TOK=$(cat "$T/data/token"); }
api(){ curl -s -H "X-Ceo-Token: $TOK" ${2:+-d "$2"} http://127.0.0.1:6902/api/$1; }
st(){ api state | grep -o "\"$1\":\"\?[^,\"}]*" | head -1 | sed 's/.*://;s/"//'; }
ok(){ if eval "$2"; then echo "LULUS $1"; else echo "GAGAL $1"; api state; echo; FAIL=1; fi; }
FAIL=0; run; api settings "{\"dir\":\"$W/out\",\"max\":3,\"quiet\":true}" >/dev/null
U='{"url":"http://127.0.0.1:6901/f.bin?t=1"}'
api add "$U" >/dev/null; sleep 4
ok "peta potongan" 'api state | grep -q "\"pieces\":\"[0-9]"'
ok "paralel" '[ "$(st conns)" -gt 1 ]'
api add '{"url":"http://127.0.0.1:6901/f.bin?t=2"}' >/dev/null
ok "tidak dobel" '[ "$(api state | grep -o "\"id\"" | wc -l)" = 1 ]'
ID=$(st id); api act "{\"id\":\"$ID\",\"action\":\"pause\"}" >/dev/null; A=$(st done); sleep 2
ok "jeda" '[ "$(st state)" = paused ] && [ "$(st done)" = "$A" ] && [ "$A" -gt 0 ]'
api act "{\"id\":\"$ID\",\"action\":\"resume\"}" >/dev/null; sleep 5
B=$(st done); kill -9 $APP; taskkill //F //PID $(cat /proc/$APP/winpid 2>/dev/null || echo 0) >/dev/null 2>&1; sleep 3; run
ok "lanjut setelah aplikasi dimatikan paksa" 'sleep 3; [ "$(st done)" -ge "$B" ]'
kill $SRV; sleep 8
ok "server mati: tetap antre" '[ "$(st state)" != error ] && [ "$(st state)" != expired ]'
"$T/srv.exe" "$W/src.bin" 127.0.0.1:6901 & SRV=$!
for i in $(seq 90); do [ "$(st state)" = done ] && break; sleep 1; done
ok "selesai & utuh" 'cmp -s "$T/src.bin" "$T/out/f.bin"'
head -c 20000000 "$T/src.bin" > "$T/half.bin"
api add "{\"url\":\"http://127.0.0.1:6901/g.bin\",\"partial\":\"$W/half.bin\"}" >/dev/null
for i in $(seq 90); do [ "$(st state)" = done ] && break; sleep 1; done
ok "sambung berkas setengah jadi" 'cmp -s "$T/src.bin" "$T/out/g.bin"'
ok "riwayat & meteran" 'api history | grep -q g.bin && api state | grep -q "\"ramTotal\":[1-9]"'
api settings "{\"max\":2,\"sort\":true,\"limit\":0,\"quiet\":true}" >/dev/null
api add '{"url":"http://127.0.0.1:6901/h.zip","later":true}' >/dev/null
ok "folder per jenis & dijeda" '[ "$(st state)" = paused ] && api state | grep -q Arsip'
echo sisa > "$T/out/x.crdownload"
ok "sisa unduhan terlihat" 'api storage | grep -q x.crdownload'
ok "hapus di luar folder ditolak" 'api recycle "{\"path\":\"$W/src.bin\"}" | grep -q error && [ -f "$T/src.bin" ]'
api quit '{}' >/dev/null; kill $SRV; sleep 2; rm -rf "$T"; exit $FAIL
