#!/usr/bin/env bash
# Uji end-to-end alur auth: nginx (tanpa TLS, port tinggi) + gate serve + server dev palsu.
# Syarat: nginx, python3, curl, dan Go ada. Tidak butuh root; semua di folder temp.
# Tidak menguji: TLS (ssl_reject_handshake diganti return 444 di blok catch-all), Cloudflare, dan websocket.
set -euo pipefail
export PATH="$HOME/.local/go/bin:$PATH"
cd "$(dirname "$0")/.."

T=$(mktemp -d)
PIDS=()
cleanup() {
  for p in "${PIDS[@]:-}"; do [ -n "$p" ] && kill "$p" 2>/dev/null || true; done
  rm -rf "$T"
}
trap cleanup EXIT

GATE_PORT=18787; NGX_PORT=18080; MAP_PORT=18081; HTTP_PORT=18082; DEV_PORT=3999; DOM=example.test
PW="pw-uji-123"
fail() { echo "GAGAL: $*" >&2; exit 1; }
code() { curl -s -o /dev/null -w '%{http_code}' "$@"; }

go build -o "$T/gate" ./cmd/gate
HASH=$(printf '%s\n' "$PW" | "$T/gate" hash-password)
SECRET=$("$T/gate" totp-setup | sed -n 's/^secret: //p')
totp() { python3 - "$SECRET" <<'EOF'
import base64, hmac, hashlib, struct, sys, time
k = base64.b32decode(sys.argv[1] + "=" * (-len(sys.argv[1]) % 8))
c = struct.pack(">Q", int(time.time()) // 30)
h = hmac.new(k, c, hashlib.sha1).digest()
o = h[-1] & 15
print("%06d" % ((struct.unpack(">I", h[o:o+4])[0] & 0x7fffffff) % 1000000))
EOF
}

mkdir -p "$T/dev" "$T/projects"
echo "halo dari app dev" > "$T/dev/index.html"
# App dev palsu: melayani berkas statis, /echo-cookie mengembalikan header Cookie yang
# diterimanya (plus Cloudflare-CDN-Cache-Control milik app), dan POST membaca seluruh body lalu membalas 200 (uji batas ukuran upload).
cat > "$T/devserver.py" <<'PYEOF'
import functools, sys
from http.server import SimpleHTTPRequestHandler, ThreadingHTTPServer
root, port = sys.argv[1], int(sys.argv[2])
class H(SimpleHTTPRequestHandler):
    def log_message(self, *a): pass
    def _ok(self, body):
        self.send_response(200)
        self.send_header("Content-Length", str(len(body)))
        self.send_header("Cloudflare-CDN-Cache-Control", "max-age=3600")  # nginx harus menimpanya
        self.end_headers()
        self.wfile.write(body)
    def do_GET(self):
        if self.path.split("?")[0] == "/echo-cookie":
            self._ok(self.headers.get("Cookie", "").encode())
        else:
            super().do_GET()
    def do_POST(self):
        n = int(self.headers.get("Content-Length", 0))
        while n > 0:
            d = self.rfile.read(min(n, 65536))
            if not d: break
            n -= len(d)
        self._ok(b"ok")
ThreadingHTTPServer(("127.0.0.1", port), functools.partial(H, directory=root)).serve_forever()
PYEOF
python3 "$T/devserver.py" "$T/dev" "$DEV_PORT" >/dev/null 2>&1 &
PIDS+=($!)

cat > "$T/config.json" <<EOF
{"listen":"127.0.0.1:$GATE_PORT","domain":"$DOM","db_path":"$T/gate.db",
 "password_hash":"$HASH","totp_secret":"$SECRET","projects_root":"$T/projects"}
EOF
"$T/gate" serve -config "$T/config.json" >"$T/gate.log" 2>&1 &
GATE_PID=$!
PIDS+=("$GATE_PID")

# Ubah contoh nginx jadi uji lokal: tanpa TLS; blok redirect port 80 pindah ke port tinggi.
cp deploy/cloudflare-realip.conf "$T/cloudflare-realip.conf"
python3 - "$T" "$NGX_PORT" "$DOM" "$GATE_PORT" "$MAP_PORT" "$HTTP_PORT" <<'EOF'
import re, sys
t, port, dom, gate_port, map_port, http_port = sys.argv[1:]
s = open("deploy/nginx.conf.example").read()
s = s.replace("domainmu\\.com", dom.replace(".", "\\.")).replace("domainmu.com", dom)
s = s.replace("127.0.0.1:8787", "127.0.0.1:" + gate_port)
s = s.replace("listen 80;", "listen 127.0.0.1:" + http_port + ";", 1)
# http2 tetap menyala (h2c "prior knowledge" tanpa TLS) supaya GET HTTP/2 tanpa Content-Length bisa diuji.
s = re.sub(r"\s*listen 443 ssl;\n\s*http2 on;", f"\n    listen 127.0.0.1:{port};\n    http2 on;", s)
s = re.sub(r"\s*ssl_certificate(_key)?\s+[^;]+;", "", s)
# Blok catch-all (default_server) ikut dipindah ke port uji; handshake TLS tak bisa diuji, jadi tinggal return 444.
s = s.replace("listen 80 default_server;", "listen 127.0.0.1:" + http_port + " default_server;", 1)
s = s.replace("listen 443 ssl default_server;", "listen 127.0.0.1:" + port + " default_server;\n    http2 on;", 1)
s = s.replace("ssl_reject_handshake on;", "", 1)
s = re.sub(r"/var/log/nginx/", t + "/", s)
# Snippet realip diarahkan ke salinan di folder temp (nginx -t ikut memeriksa isinya).
s = s.replace("/etc/nginx/snippets/cloudflare-realip.conf", t + "/cloudflare-realip.conf")
# Server khusus uji: memantulkan isi $devgate_upstream_cookie (hasil map di contoh nginx).
s += ("\nserver {\n  listen 127.0.0.1:" + map_port + ";\n"
      "  location / { return 200 \"[$devgate_upstream_cookie]\"; }\n}\n")
open(t + "/sites.conf", "w").write(s)
open(t + "/nginx.conf", "w").write(
    f"pid {t}/nginx.pid;\nerror_log {t}/error.log;\nevents {{}}\n"
    f"http {{\n  access_log off;\n  client_body_temp_path {t}/b; proxy_temp_path {t}/p;\n"
    f"  fastcgi_temp_path {t}/f; uwsgi_temp_path {t}/u; scgi_temp_path {t}/s;\n"
    f"  include {t}/sites.conf;\n}}\n")
EOF
nginx -t -c "$T/nginx.conf" -p "$T" 2>&1 | tail -2
nginx -c "$T/nginx.conf" -p "$T"
PIDS+=("$(cat "$T/nginx.pid")")

for i in $(seq 1 30); do curl -s "http://127.0.0.1:$GATE_PORT/" -o /dev/null && curl -s "http://127.0.0.1:$DEV_PORT/" -o /dev/null && break; sleep 0.2; done

U="http://127.0.0.1:$NGX_PORT"
DEVH="$DEV_PORT-dev.$DOM"
OTHERH="3998-dev.$DOM"; GATEH="gate.$DOM"

C=$(code -H "Host: $DEVH" "$U/"); [ "$C" = 401 ] || { tail -n 5 "$T/error.log"; tail -n 5 "$T/gate.log" >&2; fail "tanpa cookie harus 401, dapat $C"; }

curl -s -D "$T/login.h" -o /dev/null -H "Host: $GATEH" -H 'Content-Type: application/json' \
  -d "{\"password\":\"$PW\",\"totp\":\"$(totp)\"}" "$U/api/login"
OWNER=$(sed -n 's/^[Ss]et-[Cc]ookie: \(gate_owner=[^;]*\).*/\1/p' "$T/login.h" | tr -d '\r')
[ -n "$OWNER" ] || fail "login tidak memberi cookie pemilik"

OPEN=$(curl -s -H "Host: $GATEH" -H "Cookie: $OWNER" -H 'Content-Type: application/json' \
  -d "{\"port\":$DEV_PORT}" "$U/api/open")
TOKEN=$(printf '%s' "$OPEN" | python3 -c 'import json,sys,urllib.parse as u; print(u.parse_qs(u.urlparse(json.load(sys.stdin)["url"]).query)["t"][0])') \
  || fail "api/open tidak memberi url: $OPEN"

curl -s -D "$T/ex.h" -o /dev/null -H "Host: $DEVH" "$U/?t=$TOKEN"
grep -q '^HTTP/[0-9.]* 302' "$T/ex.h" || fail "penukaran token harus 302"
tr -d '\r' < "$T/ex.h" | grep -qi '^location: /$' || { cat "$T/ex.h" >&2; fail "Location harus / tanpa t="; }
grep -qi '^referrer-policy: no-referrer' "$T/ex.h" || fail "Referrer-Policy kurang"
ACCESS=$(sed -n 's/^[Ss]et-[Cc]ookie: \(__Host-gate_s=[^;]*\).*/\1/p' "$T/ex.h" | tr -d '\r')
[ -n "$ACCESS" ] || fail "tidak ada cookie akses"

BODY=$(curl -s -H "Host: $DEVH" -H "Cookie: $ACCESS" "$U/")
[ "$BODY" = "halo dari app dev" ] || fail "proxy ke app dev gagal: $BODY"
[ "$(code -H "Host: $OTHERH" -H "Cookie: $ACCESS" "$U/")" = 401 ] || fail "cookie port lain harus 401"
[ "$(code -H "Host: $DEVH" "$U/?t=$TOKEN")" = 401 ] || fail "token owner dipakai ulang harus 401"

[ -s "$T/devgate-dev.access.log" ] || fail "log akses dev kosong (uji log tidak berarti)"
if grep -q "$TOKEN" "$T"/*.log; then fail "token bocor ke log"; fi

# --- Pemeriksaan tambahan ---

# (a) Cloudflare-CDN-Cache-Control: no-store ada di respons sukses maupun 401.
curl -s -D "$T/h200" -o /dev/null -H "Host: $DEVH" -H "Cookie: $ACCESS" "$U/echo-cookie" || true
curl -s -D "$T/h401" -o /dev/null -H "Host: $DEVH" "$U/" || true
for f in h200 h401; do
  tr -d '\r' < "$T/$f" | grep -qi '^cloudflare-cdn-cache-control: no-store$' \
    || { cat "$T/$f" >&2; fail "Cloudflare-CDN-Cache-Control: no-store tidak ada di respons ($f)"; }
done

# Header tidak boleh ganda walau app dev mengirim Cloudflare-CDN-Cache-Control sendiri.
[ "$(tr -d '\r' < "$T/h200" | grep -ci '^cloudflare-cdn-cache-control:')" = 1 ] || fail "Cloudflare-CDN-Cache-Control ganda"

# Blok redirect port 80: 301 membawa Cache-Control/Referrer-Policy, dan query tidak masuk log.
curl -s -D "$T/hredir" -o /dev/null -H "Host: $DEVH" "http://127.0.0.1:$HTTP_PORT/x?t=TOKENREDIR"
tr -d '\r' < "$T/hredir" | grep -q '^HTTP/[0-9.]* 301' || fail "redirect port 80 harus 301"
for h in '^cache-control: no-store$' '^referrer-policy: no-referrer$' '^location: https://'; do
  tr -d '\r' < "$T/hredir" | grep -qi "$h" || { cat "$T/hredir" >&2; fail "header redirect kurang: $h"; }
done
grep -rqF TOKENREDIR "$T"/*.log && fail "token bocor ke log lewat redirect port 80"

# (b) host port tidak sah dijawab 401 (bukan 500).
C=$(code -H "Host: 99999-dev.$DOM" "$U/"); [ "$C" = 401 ] || fail "host 99999-dev harus 401, dapat $C"
# 0-dev dan host tak dikenal tidak cocok regex server_name nginx: ditangkap blok catch-all (return 444 = koneksi
# ditutup tanpa jawaban, curl melaporkan 000), tidak pernah sampai ke blok gate atau dev.
for h in "0-dev.$DOM" "acak.$DOM" "10.0.0.1"; do
  C=$(code -H "Host: $h" "$U/" || true); [ "$C" = 000 ] || fail "host $h harus ditangkap catch-all (000), dapat $C"
done

# (c) cookie akses Gate tidak sampai ke app dev; cookie lain tetap utuh.
echocookie() { curl -s -H "Host: $DEVH" -H "Cookie: $1" "$U/echo-cookie"; }
chk() { [ "$2" = "$3" ] || fail "cookie ke app dev ($1): harapan [$3], dapat [$2]"; }
chk "hanya __Host-gate_s" "$(echocookie "$ACCESS")" ""
chk "__Host-gate_s di tengah" "$(echocookie "a=1; $ACCESS; b=2")" "a=1; b=2"
chk "__Host-gate_s di awal" "$(echocookie "$ACCESS; a=1; b=2")" "a=1; b=2"
chk "__Host-gate_s di akhir" "$(echocookie "a=1; b=2; $ACCESS")" "a=1; b=2"
# Kasus map murni (tanpa auth): tanpa cookie, tanpa __Host-gate_s, nama mirip, pemisah tanpa spasi.
mapcookie() { if [ $# -eq 0 ]; then curl -s "http://127.0.0.1:$MAP_PORT/"; else curl -s -H "Cookie: $1" "http://127.0.0.1:$MAP_PORT/"; fi; }
chk "map: tanpa Cookie" "$(mapcookie)" "[]"
chk "map: tanpa __Host-gate_s" "$(mapcookie "a=1; b=2")" "[a=1; b=2]"
chk "map: hanya __Host-gate_s" "$(mapcookie "__Host-gate_s=X")" "[]"
chk "map: awal" "$(mapcookie "__Host-gate_s=X; a=1; b=2")" "[a=1; b=2]"
chk "map: tengah" "$(mapcookie "a=1; __Host-gate_s=X; b=2")" "[a=1; b=2]"
chk "map: akhir" "$(mapcookie "a=1; b=2; __Host-gate_s=X")" "[a=1; b=2]"
chk "map: tanpa spasi" "$(mapcookie "a=1;__Host-gate_s=X;b=2")" "[a=1;b=2]"
chk "map: spasi sebelum =" "$(mapcookie "a=1; __Host-gate_s =X; b=2")" "[a=1; b=2]"
chk "map: spasi sebelum =, awal" "$(mapcookie "__Host-gate_s =X; a=1")" "[a=1]"
chk "map: spasi sebelum =, akhir" "$(mapcookie "a=1; __Host-gate_s  =X")" "[a=1]"
chk "map: spasi sebelum =, hanya __Host-gate_s" "$(mapcookie "__Host-gate_s =X")" "[]"
chk "map: tab di depan, hanya __Host-gate_s" "$(mapcookie "$(printf '\t__Host-gate_s=X')")" "[]"
chk "map: tab di depan, awal" "$(mapcookie "$(printf '\t__Host-gate_s=X; a=1')")" "[a=1]"
chk "map: tab sebelum =" "$(mapcookie "$(printf 'a=1; __Host-gate_s\t=X; b=2')")" "[a=1; b=2]"
chk "map: nama mirip" "$(mapcookie "my__Host-gate_s=1; __Host-gate_s_x=2; a=3")" "[my__Host-gate_s=1; __Host-gate_s_x=2; a=3]"
chk "map: nama mirip 2" "$(mapcookie "my___Host-gate_s=1; x__Host-gate_s=2; __Host-gate_s=X; a=3")" "[my___Host-gate_s=1; x__Host-gate_s=2; a=3]"
chk "map: nama mirip + __Host-gate_s awal" "$(mapcookie "__Host-gate_s=X; x__Host-gate_s=2")" "[x__Host-gate_s=2]"
chk "map: nama mirip + __Host-gate_s akhir" "$(mapcookie "my___Host-gate_s=1; __Host-gate_s=X")" "[my___Host-gate_s=1]"
# Nama cookie lama (`gate_s`, sebelum putaran 9) bukan cookie akses lagi: tidak dibuang map, dan sesinya tak
# berlaku walau nilainya sid yang sah.
chk "map: nama lama tak dibuang" "$(mapcookie "gate_s=X; a=1")" "[gate_s=X; a=1]"
C=$(code -H "Host: $DEVH" -H "Cookie: gate_s=${ACCESS#*=}" "$U/"); [ "$C" = 401 ] || fail "cookie nama lama harus 401, dapat $C"

# (e) upload 2 MB ke app dev tidak ditolak nginx dengan 413.
head -c 2097152 /dev/zero > "$T/body.bin"
C=$(code -X POST -H "Host: $DEVH" -H "Cookie: $ACCESS" -H 'Content-Type: application/octet-stream' \
  --data-binary "@$T/body.bin" "$U/upload")
[ "$C" != 413 ] || fail "upload 2 MB ditolak 413"
[ "$C" = 200 ] || fail "upload 2 MB harus sampai ke app dev (200), dapat $C"

# (f) POST besar TANPA akses: dijawab 401 polos, dan body tidak ditulis ke file sementara nginx. File itu
# langsung di-unlink oleh nginx, jadi terlihat hanya lewat /proc/<worker>/fd. Kontrol positif: POST yang sama
# DENGAN cookie sah memang membuat file sementara (membuktikan deteksinya tidak kosong).
tmp_body_fds() {
  local p f
  for p in $(pgrep -P "$(cat "$T/nginx.pid")"); do
    for f in /proc/$p/fd/*; do
      case "$(readlink "$f" 2>/dev/null)" in "$T"/b/*) echo x ;; esac
    done
  done
}
head -c 2097152 /dev/zero > "$T/body2m.bin"
# Jawaban 401 untuk POST tanpa akses sama dengan 401 polos untuk GET (isi, Content-Type, no-store).
curl -s -D "$T/hpost" -o "$T/bpost" -X POST -H "Host: $DEVH" -H 'Content-Type: application/octet-stream' --data-binary 'x' "$U/upload" || true
tr -d '\r' < "$T/hpost" | grep -q '^HTTP/[0-9.]* 401' || { cat "$T/hpost" >&2; fail "POST tanpa akses harus 401"; }
[ "$(cat "$T/bpost")" = unauthorized ] || fail "badan 401 POST harus 'unauthorized'"
for h in '^content-type: text/plain; charset=utf-8$' '^cache-control: no-store$' '^cloudflare-cdn-cache-control: no-store$'; do
  tr -d '\r' < "$T/hpost" | grep -qi "$h" || { cat "$T/hpost" >&2; fail "header 401 POST kurang: $h"; }
done
curl -s -o /dev/null -X POST -H "Host: $DEVH" -H 'Content-Type: application/octet-stream' --limit-rate 400k \
  --data-binary "@$T/body2m.bin" "$U/upload" &
UPL=$!
for i in $(seq 1 8); do
  sleep 0.25
  [ -z "$(tmp_body_fds)" ] || { kill "$UPL" 2>/dev/null; fail "POST besar tanpa akses menulis body ke file sementara nginx"; }
done
kill "$UPL" 2>/dev/null || true; wait "$UPL" 2>/dev/null || true
# GET dengan body (Content-Length maupun chunked) TANPA akses: juga 401 polos dan tidak ada file sementara.
# Penjaga method saja tidak cukup: GET boleh membawa body. Penjaga $devgate_has_body menolaknya sebelum body dibaca.
for mode in cl chunked; do
  extra=()
  [ "$mode" = chunked ] && extra=(-H 'Transfer-Encoding: chunked')
  C=$(code -X GET -H "Host: $DEVH" -H 'Content-Type: application/octet-stream' "${extra[@]}" --data-binary 'x' "$U/upload")
  [ "$C" = 401 ] || fail "GET+body ($mode) tanpa akses harus 401, dapat $C"
  [ "$(curl -s -X GET -H "Host: $DEVH" "${extra[@]}" --data-binary 'x' "$U/upload")" = unauthorized ] || fail "badan 401 GET+body ($mode) harus 'unauthorized'"
  curl -s -o /dev/null -X GET -H "Host: $DEVH" -H 'Content-Type: application/octet-stream' "${extra[@]}" --limit-rate 400k \
    --data-binary "@$T/body2m.bin" "$U/upload" &
  UPL=$!
  for i in $(seq 1 8); do
    sleep 0.25
    [ -z "$(tmp_body_fds)" ] || { kill "$UPL" 2>/dev/null; fail "GET+body ($mode) tanpa akses menulis body ke file sementara nginx"; }
  done
  kill "$UPL" 2>/dev/null || true; wait "$UPL" 2>/dev/null || true
done
# GET HTTP/2 TANPA Content-Length tetapi dengan body (stream dari stdin): tidak terlihat oleh $devgate_has_body,
# jadi jaring terakhir `client_max_body_size 1` di @exchange yang menolak (413 atau 401), tanpa file sementara.
# Pipeline di latar: $! adalah PID curl yang sebenarnya (elemen terakhir), bukan subshell; masuk PIDS supaya trap
# cleanup membunuhnya bila tes gagal di tengah jalan.
head -c 2097152 /dev/zero | curl -s -o "$T/h2out" -w '%{http_code}' --http2-prior-knowledge --limit-rate 400k \
  -X GET -T - -H "Host: $DEVH" "$U/upload" > "$T/h2code" 2>/dev/null &
UPL=$!
PIDS+=("$UPL")
for i in $(seq 1 12); do # sampai ~3 detik; ditolak dini selesai seketika, unggahan penuh 2 MB @400k butuh ~5 detik
  [ -z "$(tmp_body_fds)" ] || { kill "$UPL" 2>/dev/null; fail "GET HTTP/2 tanpa Content-Length tanpa akses menulis body ke file sementara nginx"; }
  kill -0 "$UPL" 2>/dev/null || break
  sleep 0.25
done
if kill -0 "$UPL" 2>/dev/null; then kill "$UPL" 2>/dev/null; fail "curl h2 GET+body belum selesai setelah ~3 detik (nginx tidak menolak dini)"; fi
wait "$UPL" 2>/dev/null || true
H2S=$(cat "$T/h2code")
case "$H2S" in 413|401) ;; *) fail "GET HTTP/2 tanpa Content-Length tanpa akses harus 413 atau 401, dapat [$H2S]" ;; esac
H2C=$(code --http2-prior-knowledge -H "Host: $DEVH" "$U/")
[ "$H2C" = 401 ] || fail "GET HTTP/2 biasa tanpa akses harus 401 (h2c aktif?), dapat $H2C"
# Penukaran token GET biasa (tanpa body) tetap 302; upload sah dengan cookie tetap lolos (dicek di (e) dan kontrol positif).
curl -s -D "$T/ex2.h" -o /dev/null -H "Host: $DEVH" "$U/?t=TOKENTIDAKDIKENAL"
tr -d '\r' < "$T/ex2.h" | grep -q '^HTTP/[0-9.]* 401' || fail "token tak dikenal tanpa body harus 401 polos"

curl -s -o /dev/null -X POST -H "Host: $DEVH" -H "Cookie: $ACCESS" -H 'Content-Type: application/octet-stream' --limit-rate 400k \
  --data-binary "@$T/body2m.bin" "$U/upload" &
UPL=$!
seen=
for i in $(seq 1 20); do
  sleep 0.25
  [ -z "$(tmp_body_fds)" ] || { seen=1; break; }
done
kill "$UPL" 2>/dev/null || true; wait "$UPL" 2>/dev/null || true
[ -n "$seen" ] || fail "kontrol positif: POST dengan cookie sah tidak terlihat membuat file sementara (deteksi tidak valid)"

# (e) atribut cookie akses (syarat awalan __Host-: Secure, Path=/, tanpa Domain).
SC=$(tr -d '\r' < "$T/ex.h" | grep -i '^set-cookie: __Host-gate_s=') || { cat "$T/ex.h" >&2; fail "Set-Cookie __Host-gate_s tidak ada"; }
case "$SC" in *"; Secure"*) ;; *) fail "Set-Cookie tanpa Secure: $SC";; esac
case "$SC" in *"; Path=/;"*|*"; Path=/") ;; *) fail "Set-Cookie harus Path=/ persis (bukan /sub): $SC";; esac
case "$SC" in *[Dd]omain=*) fail "Set-Cookie tidak boleh memuat Domain: $SC";; esac

# (f) pakai ulang sesi (link bagikan): dengan cookie sah milik link yang sama tidak ada sesi baru.
SHARE=$(curl -s -H "Host: $GATEH" -H "Cookie: $OWNER" -H 'Content-Type: application/json' \
  -d "{\"port\":$DEV_PORT,\"label\":\"e2e\"}" "$U/api/links")
STOK=$(printf '%s' "$SHARE" | python3 -c 'import json,sys,urllib.parse as u; print(u.parse_qs(u.urlparse(json.load(sys.stdin)["url"]).query)["t"][0])') \
  || fail "api/links tidak memberi url: $SHARE"
setcookie() { tr -d '\r' < "$1" | sed -n 's/^[Ss]et-[Cc]ookie: \(__Host-gate_s=[^;]*\).*/\1/p'; }
curl -s -D "$T/s1.h" -o /dev/null -H "Host: $DEVH" "$U/?t=$STOK"
grep -q '^HTTP/[0-9.]* 302' "$T/s1.h" || fail "penukaran link bagikan harus 302"
SA=$(setcookie "$T/s1.h"); [ -n "$SA" ] || fail "link bagikan tanpa cookie akses"
curl -s -D "$T/s2.h" -o /dev/null -H "Host: $DEVH" -H "Cookie: $SA" "$U/?t=$STOK"
grep -q '^HTTP/[0-9.]* 302' "$T/s2.h" || { cat "$T/s2.h" >&2; fail "pakai ulang sesi harus 302"; }
tr -d '\r' < "$T/s2.h" | grep -qi '^location: /$' || fail "pakai ulang: Location harus / tanpa t="
! grep -qi '^set-cookie:' "$T/s2.h" || { cat "$T/s2.h" >&2; fail "pakai ulang sesi tidak boleh memuat header Set-Cookie apa pun"; }
[ "$(code -H "Host: $DEVH" -H "Cookie: $SA" "$U/")" = 200 ] || fail "cookie sesi pertama harus tetap sah setelah dipakai ulang"
curl -s -D "$T/s3.h" -o /dev/null -H "Host: $DEVH" "$U/?t=$STOK"
SB=$(setcookie "$T/s3.h"); [ -n "$SB" ] && [ "$SB" != "$SA" ] || fail "tanpa cookie harus terbit sesi baru yang berbeda"

# (h) token Gate yang disamarkan (nama `%74` atau nilai ber-escape) diperlakukan sama seperti `t=`: ditukar/dibuang,
# tidak pernah diteruskan ke app dev, juga dengan cookie sah (app dev mendecode query sendiri).
ENC="$(printf '%s' "${STOK%?}")%$(printf '%02X' "'${STOK: -1}")"
for Q in "%74=$STOK" "t=$ENC" "%74=$ENC" "x=1&%74=$STOK"; do
  for CK in "" "$SA"; do
    if [ -n "$CK" ]; then curl -s -D "$T/h.h" -o /dev/null -H "Host: $DEVH" -H "Cookie: $CK" "$U/?$Q"
    else curl -s -D "$T/h.h" -o /dev/null -H "Host: $DEVH" "$U/?$Q"; fi
    grep -q '^HTTP/[0-9.]* 302' "$T/h.h" || { cat "$T/h.h" >&2; fail "token tersamar ($Q, cookie '${CK:+ada}') harus ditukar (302), bukan diteruskan"; }
    LOC=$(tr -d '\r' < "$T/h.h" | sed -n 's/^[Ll]ocation: //p')
    case "$LOC" in "/"|"/?x=1") ;; *) fail "Location masih memuat parameter t tersamar ($Q): $LOC";; esac
  done
done
# Token yang sudah terpakai (owner) tetap dikenal: dengan cookie sah dibersihkan (302), tidak diteruskan ke app.
curl -s -D "$T/h.h" -o /dev/null -H "Host: $DEVH" -H "Cookie: $SA" "$U/?%74=$TOKEN"
grep -q '^HTTP/[0-9.]* 302' "$T/h.h" || { cat "$T/h.h" >&2; fail "%74=<token terpakai> dengan cookie sah harus dibersihkan (302)"; }

# (i) Host berhuruf besar diperlakukan sama dengan huruf kecil: nginx menurunkan huruf Host sebelum mencocokkan
# server_name regex dan mengisi $host, jadi `~` (case-sensitive) cukup dan Gate menerima nama yang sama.
UPH=$(printf '%s' "$DEVH" | tr 'a-z' 'A-Z')
[ "$UPH" != "$DEVH" ] || fail "uji huruf besar tidak berarti (Host tak berubah)"
[ "$(code -H "Host: $UPH" -H "Cookie: $SA" "$U/")" = 200 ] || fail "Host berhuruf besar dengan cookie sah harus 200 (sama dengan huruf kecil)"
[ "$(code -H "Host: $UPH" "$U/")" = 401 ] || fail "Host berhuruf besar tanpa cookie harus 401, bukan jatuh ke catch-all"
curl -s -D "$T/up.h" -o /dev/null -H "Host: $UPH" "$U/?t=$STOK"
grep -q '^HTTP/[0-9.]* 302' "$T/up.h" || { cat "$T/up.h" >&2; fail "Host berhuruf besar: penukaran token harus 302"; }

# (g) lebih dari 4 parameter t berbentuk token -> 401 polos lewat nginx (fail-closed); 4 -> alur normal.
F1=$(printf 'A%.0s' $(seq 1 43)); F2=$(printf 'B%.0s' $(seq 1 43)); F3=$(printf 'C%.0s' $(seq 1 43))
F4=$(printf 'D%.0s' $(seq 1 43)); F5=$(printf 'E%.0s' $(seq 1 43))
Q5="t=$F1&t=$F2&t=$F3&t=$F4&t=$F5&t=$STOK"
[ "$(code -H "Host: $DEVH" "$U/?$Q5")" = 401 ] || fail "5 token palsu + 1 asli tanpa cookie harus 401"
[ "$(code -H "Host: $DEVH" -H "Cookie: $SA" "$U/?$Q5")" = 401 ] || fail "5 token palsu + 1 asli dengan cookie sah harus 401"
[ "$(code -H "Host: $DEVH" -H "Cookie: $SA" "$U/?t=$F1&t=$F2&t=$F3&t=$F4&t=$F5")" = 401 ] || fail "5 token palsu dengan cookie sah harus 401"
curl -s -D "$T/s4.h" -o /dev/null -H "Host: $DEVH" "$U/?t=$F1&t=$F2&t=$F3&t=$STOK"
grep -q '^HTTP/[0-9.]* 302' "$T/s4.h" || { cat "$T/s4.h" >&2; fail "4 parameter t (satu asli) harus ditukar normal (302)"; }
[ -n "$(setcookie "$T/s4.h")" ] || fail "4 parameter t: cookie akses harus terbit"
tr -d '\r' < "$T/s4.h" | grep -qi '^location: /$' || fail "4 parameter t: semua t harus dibuang dari Location"

curl -s -o /dev/null -H "Host: $GATEH" -H "Cookie: $OWNER" -H 'Content-Type: application/json' \
  -d '{}' "$U/api/ports/$DEV_PORT/revoke-all"
[ "$(code -H "Host: $DEVH" -H "Cookie: $ACCESS" "$U/")" = 401 ] || fail "setelah cabut harus 401"

# (d) token tidak tercatat di log mana pun saat gate mati (auth_request gagal -> galat nginx).
# Dijalankan terakhir karena mematikan gate.
FAKE="TOKENPALSU$(printf 'z%.0s' $(seq 1 40))"
kill "$GATE_PID" 2>/dev/null || true
wait "$GATE_PID" 2>/dev/null || true
C=$(code -H "Host: $DEVH" "$U/?t=$FAKE")
[ "$C" != 200 ] || fail "dengan gate mati, request tidak boleh lolos (dapat $C)"
if grep -rqF "$FAKE" "$T"/*.log; then grep -rlF "$FAKE" "$T"/*.log >&2; fail "token palsu bocor ke log saat gate mati"; fi

echo "OK: alur nginx + gate lolos"
