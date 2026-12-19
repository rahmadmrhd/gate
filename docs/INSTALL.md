# Panduan Pemasangan Dev Gate

Dokumen ini menjelaskan cara memasang Dev Gate di VPS Linux (dengan nginx, systemd, dan DNS Cloudflare). Ganti semua placeholder `domainmu.com` dan user `dev` sesuai lingkunganmu.

## Ringkasan alur

```text
PC ──HTTPS──> Cloudflare ──> nginx (VPS)
                              ├─ gate.domainmu.com      ──> 127.0.0.1:8787 (UI & API gate)
                              └─ PORT-dev.domainmu.com  ──auth_request──> 127.0.0.1:8787
                                                        ──proxy_pass──> 127.0.0.1:PORT
```

Auth service `gate` hanya listen di `127.0.0.1:8787` (tidak pernah langsung terbuka ke internet).

---

## 1. Atur record DNS di Cloudflare

1. Buka dashboard Cloudflare -> pilih domain `domainmu.com` -> **DNS** -> **Records**.
2. Tambahkan record wildcard satu tingkat:
   - **Type:** `A` (jangan buat `AAAA` kecuali server punya IPv6 dan nginx sudah `listen [::]`; lihat langkah 6)
   - **Name:** `*` (hasilnya `*.domainmu.com`)
   - **IPv4 address:** IP publik VPS
   - **Proxy status:** **Proxied** (awan oranye)

Catatan:
- Record DNS wildcard harus satu label penuh (`*.domainmu.com`); bentuk `*-dev.domainmu.com` tidak sah di DNS.
- Record eksplisit lain (mis. `app.domainmu.com`) tetap menang atas wildcard.
- Hostname gate (`gate.domainmu.com`) dan project (`3000-dev.domainmu.com`) sama-sama satu tingkat di bawah `domainmu.com`, sehingga tercakup Universal SSL Cloudflare.

---

## 2. Pasang sertifikat Cloudflare Origin CA wildcard

1. Di dashboard Cloudflare, buka **SSL/TLS** -> **Origin Server** -> **Create Certificate**.
2. Pastikan daftar hostname mencakup `domainmu.com` dan `*.domainmu.com`.
3. Simpan sertifikat dan private key di VPS:

```bash
sudo mkdir -p /etc/ssl/cloudflare
sudo nano /etc/ssl/cloudflare/domainmu.com.pem
sudo nano /etc/ssl/cloudflare/domainmu.com.key
sudo chmod 644 /etc/ssl/cloudflare/domainmu.com.pem
sudo chmod 600 /etc/ssl/cloudflare/domainmu.com.key
```

4. Di dashboard Cloudflare -> **SSL/TLS** -> **Overview**, pilih mode enkripsi **Full (strict)**.
5. Di **SSL/TLS** -> **Edge Certificates**, aktifkan **Always Use HTTPS**. Link `http://...?t=TOKEN` lalu dialihkan di edge Cloudflare dan tidak pernah sampai ke origin. Blok port 80 di nginx tetap ada sebagai cadangan: redirect 301-nya membawa `Cache-Control: no-store` dan `Referrer-Policy: no-referrer`, dan access log-nya tanpa query.

---

## 3. Cache Rule Cloudflare untuk host dev (WAJIB)

Cloudflare menyimpan berkas statis (`.js`, `.css`, `.png`, `.pdf`, dst.) berdasarkan ekstensi, bahkan bila app tidak mengirim `Cache-Control`. Respons `200` yang sudah tersimpan disajikan **dari edge Cloudflare tanpa menyentuh nginx**, jadi `auth_request` tidak dijalankan: orang tanpa cookie, atau dengan link yang sudah dicabut atau kedaluwarsa, tetap bisa mengunduh berkas itu. Pencabutan akses tidak berarti bila respons masih ada di cache.

Pertahanan berlapis dua (keduanya wajib):

1. **Cache Rule** (langkah ini): **Caching** -> **Cache Rules** -> **Create rule**.
   - Nama: `devgate bypass cache`
   - Kondisi: **Hostname** *wildcard* `*-dev.domainmu.com` (atau ekspresi `http.host wildcard "*-dev.domainmu.com"`).
   - Aksi: **Bypass cache**.
   - Simpan dan deploy. Pastikan tidak ada Page Rule atau Cache Rule lain yang lebih tinggi prioritasnya dan menyuruh cache host ini.
2. **Header dari nginx**: contoh konfigurasi sudah memasang `Cloudflare-CDN-Cache-Control: no-store` pada setiap respons host dev (cache browser dan `Cache-Control` app tidak diubah). Ini cadangan bila rule di langkah 1 salah atau terhapus.

Cara memeriksa: lihat `docs/e2e-checklist.md`, bagian cache Cloudflare (header `cf-cache-status` tidak boleh `HIT`).

---

## 4. Build dan pasang binary `gate`

Dari direktori repo ini:

```bash
go build -o gate ./cmd/gate
sudo install -m 0755 gate /usr/local/bin/gate
```

---

## 5. Buat password hash, TOTP, dan file konfigurasi

Buat direktori konfigurasi dan salin contoh konfigurasi:

```bash
sudo mkdir -p /etc/devgate
sudo cp config.example.json /etc/devgate/config.json
sudo chown dev:dev /etc/devgate/config.json
sudo chmod 600 /etc/devgate/config.json
```

### Buat hash password pemilik

```bash
/usr/local/bin/gate hash-password
```

Ketik password (tidak tampil di layar), lalu salin satu baris hash argon2id hasil keluarannya ke field `password_hash` di `/etc/devgate/config.json`. Jika suatu saat lupa password, jalankan lagi perintah ini, ganti nilai `password_hash`, lalu restart service.

### Buat secret TOTP (2FA)

```bash
/usr/local/bin/gate totp-setup
```

Perintah ini mencetak dua baris:
- `secret: ...` -> salin nilai base32 ini ke field `totp_secret` di `/etc/devgate/config.json`.
- `uri: otpauth://totp/Gate?secret=...&issuer=Gate` -> daftarkan ke aplikasi authenticator (Aegis, Ente Auth, Google Authenticator, 1Password, dll.) dengan memasukkan secret secara manual atau membuat QR lokal dari URI tersebut.

Gate menolak `totp_secret` yang kurang dari 16 karakter base32 (80 bit); secret dari `gate totp-setup` (32 karakter) sudah memenuhi.

#### Pemulihan bila kode TOTP selalu ditolak setelah jam VPS bergeser

Gate menyimpan langkah TOTP terakhir yang terpakai (tabel `totp_state`) supaya kode yang sama tidak bisa dipakai dua kali, juga setelah restart. Bila jam VPS pernah melompat maju (mis. NTP rusak) lalu dikoreksi, langkah tersimpan bisa jauh di depan jam sekarang dan menolak semua kode sampai waktu menyusul. Gate sudah mengabaikan langkah tersimpan yang lebih maju dari jam sekarang (+1 langkah) saat start dan menulis `WARN ownerauth: langkah TOTP tersimpan lebih maju dari jam sekarang, diabaikan` di journal; login berhasil berikutnya menimpanya. Bila login tetap gagal, pastikan jam VPS benar (`timedatectl`), lalu kosongkan tabelnya dan restart:

```bash
sudo systemctl stop devgate
sudo sqlite3 /var/lib/devgate/gate.db 'DELETE FROM totp_state;'
sudo systemctl start devgate
```

### Sesuaikan field lain di `/etc/devgate/config.json`

- `domain`: ganti `domainmu.com` dengan domain aslimu. Hanya hostname (huruf, angka, tanda hubung, titik); tanpa `https://`, slash, atau port.
- `gate_host`: ganti `gate.domainmu.com` (bawaan `gate.<domain>`); aturan penulisan sama dengan `domain`.
- `owner_cookie`, `access_cookie`: nama cookie (bawaan `gate_owner` dan `__Host-gate_s`); huruf, angka, dan tanda baca token RFC 6265 saja (tanpa spasi, `;`, `=`, koma, atau tanda kutip).
- `db_path`: lokasi SQLite. `config.example.json` mengisinya `/var/lib/devgate/gate.db` (folder `/var/lib/devgate` dibuat otomatis oleh systemd lewat `StateDirectory=devgate`); biarkan terisi. Bawaan kode bila dikosongkan adalah `gate.db` RELATIF terhadap direktori kerja proses, jangan dipakai di systemd.
- `projects_root`: folder yang berisi subfolder project (mis. `/home/dev/projects`).
- `exclude_dirs`: subfolder yang dilewati dari daftar project (bawaan `[".wt"]`).
- File config harus berisi tepat satu objek JSON (data sisa setelah `}` ditolak) dan tanpa field yang tidak dikenal.
- `port_min`, `port_max`, `blocklist`: rentang port (bawaan `3000`–`9999`) dan port terblokir. Port `listen` milik gate sendiri (`8787`) otomatis ikut diblokir.

---

## 6. Pasang konfigurasi nginx

Salin contoh konfigurasi dan sesuaikan domain serta path sertifikat:

```bash
sudo mkdir -p /etc/nginx/snippets
sudo cp deploy/cloudflare-realip.conf /etc/nginx/snippets/cloudflare-realip.conf
sudo cp deploy/nginx.conf.example /etc/nginx/sites-available/devgate
sudo nano /etc/nginx/sites-available/devgate
sudo ln -s /etc/nginx/sites-available/devgate /etc/nginx/sites-enabled/devgate
```

`cloudflare-realip.conf` berisi rentang IP Cloudflare (`set_real_ip_from`) dan `real_ip_header CF-Connecting-IP`. Snippet ini di-`include` hanya di blok server Gate dan blok host dev (bukan level `http`), supaya vhost lain di server yang sama tidak ikut berubah. Periksa daftar rentangnya berkala di https://www.cloudflare.com/ips/.

**Sebelum `nginx -t`: bereskan `default_server` yang sudah ada.** Contoh konfigurasi sudah berisi dua blok catch-all (`listen 80 default_server;` dan `listen 443 ssl default_server;`, lihat langkah 7), dan satu pasangan alamat:port hanya boleh punya satu `default_server`. Di Debian/Ubuntu site default bawaan juga memakainya, sehingga `nginx -t` langsung gagal dengan `a duplicate default server` bila langkah ini dilewati. Jalankan urutan ini (penjelasannya ada di langkah 7):

```bash
# 1. Siapa yang sudah memakai default_server? (semua yang muncul di port 80/443 harus dibereskan)
sudo nginx -T 2>&1 | grep -E '^# configuration file|default_server|\[emerg\]'
# 2. Hapus site default bawaan Debian/Ubuntu (berkas di sites-available boleh dibiarkan)
sudo rm -f /etc/nginx/sites-enabled/default
# 3. Baru uji sintaks dan muat ulang
sudo nginx -t
sudo systemctl reload nginx
```

Pastikan `nginx -t` bersih tanpa error. Log akses untuk host dev ditulis ke `/var/log/nginx/devgate-dev.access.log` memakai format tanpa query (`devgate_no_query`), sehingga token `?t=` tidak tercatat.

Hal lain yang diatur contoh konfigurasi (baca komentar di dalamnya):

- **error_log host dev dibatasi level `crit`** (`/var/log/nginx/devgate-dev.error.log`). Format tanpa query hanya berlaku untuk access log; error log nginx menulis `request: "GET /?t=TOKEN"` setiap ada galat (mis. app dev mati). Konsekuensinya, galat upstream (`connect() failed`, dst.) tidak tercatat di sana, jadi diagnosis lewat log nginx berkurang; lihat status project dari UI Gate. Untuk debug sementara turunkan ke `error`, lalu kembalikan dan hapus lognya.
- **Cookie akses Gate dibuang dari request ke app dev** lewat `map $http_cookie $devgate_upstream_cookie` + `proxy_set_header Cookie $devgate_upstream_cookie;`. Nama cookie bawaan `__Host-gate_s` (awalan `__Host-` membuat browser mewajibkan `Secure`, `Path=/`, tanpa `Domain`; Gate sudah memasangnya). Instalasi lama yang masih memakai nama `gate_s` wajib mengikuti langkah di "Upgrade dari cookie `gate_s`" di bawah. Bila `access_cookie` di `/etc/devgate/config.json` diubah, **ganti `__Host-gate_s` pada tiga baris regex di `map`** dengan nama yang sama; bila tidak, cookie akses bocor ke app dev. Pola `__Host-gate_s\s*=` juga membuang cookie yang ditulis `__Host-gate_s =nilai` (spasi sebelum `=`). Subrequest `/_auth` dan penukaran token tetap menerima cookie asli.
- **`client_max_body_size 100m`** di host dev, supaya upload ke app dev tidak dibalas `413` oleh batas bawaan nginx (1 MB). Ubah sesuai kebutuhan. Request **tanpa akses** yang membawa body (mis. POST besar tanpa cookie, atau GET dengan `Content-Length`/chunked) tidak ditulis ke file sementara: `@exchange` membalas `401` untuk method selain GET/HEAD dan untuk request ber-body (`$devgate_has_body`) sebelum nginx membaca body (diuji di `scripts/e2e-nginx.sh`). Batasan: HTTP/2 yang membawa body tanpa `Content-Length` dibalas `413` oleh `client_max_body_size 1` di `@exchange` (tetap tidak ditulis ke disk).
- **`limit_conn devgate_perip 200`** di host dev: batas request serentak per IP klien (status `429`). Naikkan bila muncul pada pemakaian wajar.
- **Blok gate** memakai format log tanpa query dan `error_log` level `crit` (`/var/log/nginx/devgate-gate.*.log`), sama seperti host dev.
- **Header `Cloudflare-CDN-Cache-Control: no-store`** pada host dev (lihat langkah 3).

### Upgrade dari cookie `gate_s` (instalasi lama)

Versi lama menerbitkan cookie akses `gate_s`; versi baru `__Host-gate_s`. Keputusan pemilik produk (2026-12-19): saat upgrade **semua akses lama dicabut**, tanpa map transisi. Ikuti urutan ini:

1. **Config.** Di `/etc/devgate/config.json` **hapus** baris `access_cookie` (atau ganti nilainya jadi `__Host-gate_s`). `config.example.json` lama menulis `"access_cookie": "gate_s"` secara eksplisit; bila dibiarkan, Gate tetap menerbitkan `gate_s` padahal map nginx baru hanya membuang `__Host-gate_s`, sehingga cookie akses **bocor ke app dev**. Gate mencatat peringatan saat start bila nama lama `gate_s` masih dipakai.
2. **Nginx.** Pasang ulang `map` dari `deploy/nginx.conf.example` (tiga pola `__Host-gate_s`), lalu `sudo nginx -t`.
3. **Build dan pasang binary baru, cabut semua akses lama, lalu mulai ulang.** Dari direktori repo; rantai `&&` membuat Gate TIDAK start bila ada langkah yang gagal (mis. database tak ditemukan):

```bash
go build -o gate ./cmd/gate \
  && sudo systemctl stop devgate \
  && sudo install -m 0755 gate /usr/local/bin/gate \
  && sudo -u dev /usr/local/bin/gate revoke-all -config /etc/devgate/config.json \
  && sudo nginx -t && sudo systemctl reload nginx \
  && sudo systemctl start devgate
```

Urutannya disengaja: nginx dimuat ulang (map baru aktif) SEBELUM Gate dinyalakan. Bila Gate dinyalakan lebih dulu, di jeda sebelum reload Gate sudah menerbitkan `__Host-gate_s` sementara nginx masih memakai map lama yang tidak membuangnya, sehingga cookie akses bisa ikut terkirim ke app dev. Bila `nginx -t` atau reload gagal, rantai berhenti dan Gate tetap mati: perbaiki konfigurasi nginx, lalu jalankan `sudo systemctl reload nginx && sudo systemctl start devgate`. Selama jeda ini host dev menjawab galat (Gate mati); itu wajar.

Ganti `dev` sesuai `User` di `devgate.service`. `gate revoke-all` mencetak path database absolut yang dipakai, jumlah link yang dicabut, dan jumlah sesi aktif yang terdampak; ia menolak (exit non-nol) bila berkas database tidak ada dan tidak pernah membuat database kosong. Ia menandai semua link (share dan owner) sebagai dicabut, sehingga semua sesi lama tak berlaku; link bagikan lama harus dibuat ulang dari UI. Cookie `gate_s` yang tersisa di browser tidak dikenali lagi dan tidak berbahaya. Tanpa langkah 3, sesi lama tetap tersimpan di database sampai kedaluwarsa (maksimal 24 jam).

### IPv6

Contoh konfigurasi hanya listen di IPv4. Bila memakai record `AAAA` dan server punya IPv6, buka komentar baris `listen [::]:80;` dan `listen [::]:443 ssl;` di setiap blok, **termasuk dua blok catch-all** (langkah 7). **Tanpa itu, jangan buat record `AAAA`**: request lewat IPv6 akan jatuh ke vhost default nginx, yang biasanya memakai access log `combined` dan menulis query `?t=` ke log.

### Firewall: hanya IP Cloudflare

`real_ip_header CF-Connecting-IP` hanya dipercaya untuk request dari rentang Cloudflare, tetapi tetap batasi port 80/443 di firewall (security group VPS atau `ufw`/`nftables`) **hanya untuk rentang IP Cloudflare** (daftar sama dengan `cloudflare-realip.conf`). Dengan begitu origin tidak bisa dijangkau langsung, sehingga Cloudflare (WAF, Cache Rule, rate limit) tidak bisa dilewati dan IP klien tidak bisa dipalsukan. Port SSH tetap dibatasi sendiri sesuai kebutuhan.

---

## 7. Catch-all `default_server` (WAJIB)

Tanpa vhost penangkap semua, request dengan `Host` yang tidak dikenal (alamat IP polos, domain lain yang diarahkan ke VPS, `0-dev.domainmu.com`, dst.) jatuh ke server **pertama** yang listen di port yang sama: blok gate, atau site default bawaan nginx. Site default memakai access log `combined` yang menulis URL lengkap (termasuk `?t=TOKEN`), dan blok gate akan melayani host yang bukan miliknya. Karena itu pasang dua blok catch-all yang sudah ada di bagian bawah `deploy/nginx.conf.example` (`listen 80 default_server;` dan `listen 443 ssl default_server;`) dan lakukan ini:

Pemeriksaan dan penghapusan site default (butir 0 dan 1) SUDAH dijalankan di langkah 6 sebelum `nginx -t`; bagian ini menjelaskan alasannya dan menambah pemeriksaan IPv6, TLS, dan dampak ke site lain.

0. **Periksa dulu siapa yang sudah memakai `default_server`**: `sudo nginx -T 2>&1 | grep -E '^# configuration file|default_server|\[emerg\]'` (`nginx -T` mencetak seluruh konfigurasi hasil `include`, termasuk berkas di luar `/etc/nginx/sites-enabled/`, dengan baris `# configuration file <path>` sebagai penanda asal tiap baris; `2>&1` dan `[emerg]` memperlihatkan galat bila konfigurasi saat ini sudah gagal diuji). Bila `nginx -t` atau `nginx -T` gagal, pakai cadangan `sudo grep -rn default_server /etc/nginx/`. Satu pasangan alamat:port hanya boleh punya satu `default_server`; semua yang muncul di port 80/443 harus dibereskan sebelum catch-all dipasang.
1. **Hapus site default bawaan Debian/Ubuntu**: `sudo rm /etc/nginx/sites-enabled/default` (berkasnya di `sites-available` boleh dibiarkan). Bila tidak dihapus, `nginx -t` gagal dengan `a duplicate default server` (site bawaan juga memakai `default_server`).
2. **IPv4 wajib; IPv6 mengikuti.** Catch-all harus ada untuk setiap alamat yang dipakai blok lain. Bila blok gate dan host dev memakai `listen [::]:443 ssl;` dan `listen [::]:80;`, buka juga komentar `listen [::]:80 default_server;` dan `listen [::]:443 ssl default_server;` di blok catch-all. Bila host tidak punya IPv6, biarkan semuanya terkomentar dan jangan buat record `AAAA`.
3. Blok 443 memakai `ssl_reject_handshake on;` (nginx 1.19.4+): handshake TLS ke nama yang tidak dikenal ditolak tanpa sertifikat. Pada nginx lebih lama, hapus baris itu dan tambahkan `ssl_certificate` serta `ssl_certificate_key` sembarang (self-signed). Blok 80 dan 443 sama-sama `return 444` (koneksi ditutup tanpa jawaban) dan `access_log off`.

**Dampak ke site lain di nginx yang sama:** (a) `duplicate default server` bila ada site lain yang sudah memakai `default_server` di port yang sama (hasil `nginx -T` di atas): hapus flag itu di sana, atau gabungkan catch-all dengan site tersebut. (b) Perilaku "server pertama jadi default" berubah: request dengan `Host` yang tidak cocok dengan `server_name` site mana pun (termasuk akses lewat IP polos, atau site lain yang `server_name`-nya tidak lengkap) tidak lagi jatuh ke site pertama, melainkan ditolak (handshake TLS ditolak di 443, koneksi ditutup di 80). Pastikan setiap site lain punya `server_name` yang benar sebelum reload, dan uji tiap domainnya.

Setelah semua butir selesai (termasuk IPv6 bila dipakai): `sudo nginx -t && sudo systemctl reload nginx`.

Cara memeriksa: `curl -sk --resolve acak.domainmu.com:443:127.0.0.1 https://acak.domainmu.com/` dari VPS harus gagal (handshake ditolak), dan `curl -s -H 'Host: 0-dev.domainmu.com' http://127.0.0.1/` harus menutup koneksi tanpa jawaban (`curl: (52) Empty reply from server`). `0-dev.domainmu.com` memang tidak cocok regex host dev, jadi ditangkap catch-all, bukan Gate.

---

## 8. Aktifkan service systemd

Salin file unit dan sesuaikan `User`/`Group` (ganti `dev` bila username berbeda) serta `PATH` jika Node/nvm/fnm/Go/Cargo/PHP berada di direktori home:

```bash
sudo cp deploy/devgate.service /etc/systemd/system/devgate.service
sudo nano /etc/systemd/system/devgate.service
sudo systemctl daemon-reload
sudo systemctl enable --now devgate
```

Periksa status dan log service:

```bash
sudo systemctl status devgate
journalctl -u devgate -f
```

Buka `https://gate.domainmu.com` di browser, lalu login memakai password dan kode TOTP 6 digit.

---

## 9. Aturan bind server dev (WAJIB `127.0.0.1`)

Dev Gate **hanya** menampilkan dan mem-proxy server yang listen di `127.0.0.1`:

- Server yang bind ke `0.0.0.0` atau `::1` **diblokir** (tampil sebagai status **bind terblokir**, tidak bisa dibuka atau dibagikan, dan akses langsung membalas `401`).
- Alasannya: `0.0.0.0` bisa terbuka langsung lewat port forwarding tanpa melewati gate, sedangkan `::1` tidak terjangkau oleh `proxy_pass http://127.0.0.1:$port`.
- Saat menjalankan project dari UI, gate otomatis menyuntikkan environment variable `HOST=127.0.0.1` dan `PORT=<port tetap project>`. Bila server dev tidak otomatis menghormati env tersebut, berikan argumen bind secara eksplisit (mis. lewat script project atau custom command).

---

## 10. Catatan per framework

Karena nginx meneruskan header `Host` asli (`PORT-dev.domainmu.com`), beberapa framework yang memeriksa `Host` atau URL proxy perlu penyesuaian kecil.

### Vite

1. Pastikan server dev bind ke `127.0.0.1` (mis. `vite --host 127.0.0.1`, atau lewat `server.host: '127.0.0.1'`).
2. Vite versi baru memblokir `Host` selain `localhost`. Tambahkan domain ke `server.allowedHosts` di `vite.config.js` / `vite.config.ts`:

```js
export default defineConfig({
  server: {
    host: '127.0.0.1',
    allowedHosts: ['.domainmu.com'],
  },
});
```

### Laravel

1. Jalankan dengan bind loopback: `php artisan serve --host=127.0.0.1 --port=$PORT`.
2. Aktifkan **Trusted Proxies** supaya Laravel mengenali header `X-Forwarded-Proto: https` dan `X-Forwarded-Host` dari nginx/Cloudflare (mencegah link/aset menghasilkan `http://`).
   - Pada Laravel 11+, di `bootstrap/app.php`:
     ```php
     ->withMiddleware(function (Middleware $middleware) {
         $middleware->trustProxies(at: '*');
     })
     ```
   - Pada Laravel 10 ke bawah, atur `protected $proxies = '*';` (atau `['127.0.0.1']`) di `app/Http/Middleware/TrustProxies.php`.

### Framework lain

- **Next.js:** `next dev -H 127.0.0.1 -p $PORT`
- **Django:** `python manage.py runserver 127.0.0.1:$PORT` dan tambahkan `.domainmu.com` ke `ALLOWED_HOSTS` (serta `CSRF_TRUSTED_ORIGINS = ['https://*.domainmu.com']`).
- **Rails:** `bin/rails server -b 127.0.0.1 -p $PORT` dan tambahkan `config.hosts << /\.domainmu\.com$/` di `config/environments/development.rb`.
- **Go:** listen di `127.0.0.1:<port>` (bukan `:<port>` yang berarti semua antarmuka).

---

## 11. Peringatan keamanan

- **Sesi pemilik sangat berkuasa:** sesi login di `gate.domainmu.com` bisa menjalankan dan menghentikan server project di VPS (meski menambah/mengubah/menghapus custom command tetap meminta password ulang). Gunakan password kuat, jaga aplikasi TOTP, dan logout bila memakai perangkat bersama.
- **Link bagikan memberi akses penuh ke app dev:** penerima link bisa mengakses seluruh aplikasi dev tersebut, termasuk panel admin, debug toolbar, atau halaman tanpa autentikasi di mode development. **Jangan bagikan link ke orang yang tidak dipercaya**, dan segera klik **Cabut** bila link sudah tidak diperlukan.
- **Lindungi `/etc/devgate/config.json`:** file ini berisi `password_hash` dan `totp_secret`; pastikan izinnya `600` dan jangan pernah dimasukkan ke git atau log.
- **IP klien (`CF-Connecting-IP`):** contoh nginx memakai modul `realip` lewat snippet `cloudflare-realip.conf` (`set_real_ip_from` rentang Cloudflare + `real_ip_header CF-Connecting-IP`) di blok server Gate dan host dev, sehingga header itu hanya dipercaya bila request benar-benar datang dari Cloudflare. Klien yang menjangkau VPS langsung tidak bisa memalsukan IP untuk menghindari batas percobaan login. Perbarui daftar rentang dari https://www.cloudflare.com/ips/ secara berkala dan batasi firewall hanya untuk IP Cloudflare (lihat langkah 6).
- **Cache Cloudflare:** Cache Rule **Bypass cache** untuk `*-dev.domainmu.com` wajib (langkah 3). Tanpa itu, berkas statis yang tersimpan di edge bisa diunduh tanpa melewati auth, termasuk setelah link dicabut.
- **Batasan yang diketahui: WebSocket yang sudah terbuka tidak ikut terputus.** Auth hanya diperiksa saat request upgrade. Koneksi WebSocket (HMR dll.) yang sudah tersambung tetap hidup walau link dicabut atau kedaluwarsa setelahnya, sampai koneksi itu tutup sendiri (batas `proxy_read_timeout 1h` bila idle). Cabut akses lalu restart project bila koneksi yang sedang terbuka harus ikut putus; sambungan baru setelah pencabutan ditolak. Ini batasan yang didokumentasikan (keputusan pemilik produk 2026-12-19).
