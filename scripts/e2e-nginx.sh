#!/usr/bin/env bash
# Uji end-to-end alur auth: nginx (tanpa TLS, port tinggi) + gate serve + server dev palsu.
# Syarat: nginx, python3, curl, dan Go ada. Tidak butuh root; semua di folder temp.
# Tidak menguji: TLS, Cloudflare, dan websocket.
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

GATE_PORT=18787; NGX_PORT=18080; DEV_PORT=3999; DOM=example.test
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
(cd "$T/dev" && exec python3 -m http.server "$DEV_PORT" --bind 127.0.0.1 >/dev/null 2>&1) &
PIDS+=($!)

cat > "$T/config.json" <<EOF
{"listen":"127.0.0.1:$GATE_PORT","domain":"$DOM","db_path":"$T/gate.db",
 "password_hash":"$HASH","totp_secret":"$SECRET","projects_root":"$T/projects"}
EOF
"$T/gate" serve -config "$T/config.json" >"$T/gate.log" 2>&1 &
PIDS+=($!)

# Ubah contoh nginx jadi uji lokal: tanpa TLS dan tanpa blok redirect port 80.
python3 - "$T" "$NGX_PORT" "$DOM" "$GATE_PORT" <<'EOF'
import re, sys
t, port, dom, gate_port = sys.argv[1:]
s = open("deploy/nginx.conf.example").read()
s = s.replace("domainmu\\.com", dom.replace(".", "\\.")).replace("domainmu.com", dom)
s = s.replace("127.0.0.1:8787", "127.0.0.1:" + gate_port)
s = re.sub(r"server \{\s*listen 80;.*?\n\}\n", "", s, count=1, flags=re.S)
s = re.sub(r"\s*listen 443 ssl;\n\s*http2 on;", f"\n    listen 127.0.0.1:{port};", s)
s = re.sub(r"\s*ssl_certificate(_key)?\s+[^;]+;", "", s)
s = re.sub(r"/var/log/nginx/", t + "/", s)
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

for i in $(seq 1 30); do curl -s "http://127.0.0.1:$GATE_PORT/" -o /dev/null && break; sleep 0.2; done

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
ACCESS=$(sed -n 's/^[Ss]et-[Cc]ookie: \(gate_s=[^;]*\).*/\1/p' "$T/ex.h" | tr -d '\r')
[ -n "$ACCESS" ] || fail "tidak ada cookie akses"

BODY=$(curl -s -H "Host: $DEVH" -H "Cookie: $ACCESS" "$U/")
[ "$BODY" = "halo dari app dev" ] || fail "proxy ke app dev gagal: $BODY"
[ "$(code -H "Host: $OTHERH" -H "Cookie: $ACCESS" "$U/")" = 401 ] || fail "cookie port lain harus 401"
[ "$(code -H "Host: $DEVH" "$U/?t=$TOKEN")" = 401 ] || fail "token owner dipakai ulang harus 401"

[ -s "$T/devgate-dev.access.log" ] || fail "log akses dev kosong (uji log tidak berarti)"
if grep -q "$TOKEN" "$T"/*.log; then fail "token bocor ke log"; fi

curl -s -o /dev/null -H "Host: $GATEH" -H "Cookie: $OWNER" -H 'Content-Type: application/json' \
  -d '{}' "$U/api/ports/$DEV_PORT/revoke-all"
[ "$(code -H "Host: $DEVH" -H "Cookie: $ACCESS" "$U/")" = 401 ] || fail "setelah cabut harus 401"

echo "OK: alur nginx + gate lolos"
