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
   - **Type:** `A` (atau `AAAA` untuk IPv6)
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

---

## 3. Build dan pasang binary `gate`

Dari direktori repo ini:

```bash
go build -o gate ./cmd/gate
sudo install -m 0755 gate /usr/local/bin/gate
```

---

## 4. Buat password hash, TOTP, dan file konfigurasi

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

### Sesuaikan field lain di `/etc/devgate/config.json`

- `domain`: ganti `domainmu.com` dengan domain aslimu.
- `gate_host`: ganti `gate.domainmu.com` (bawaan `gate.<domain>`).
- `db_path`: lokasi SQLite (bawaan `/var/lib/devgate/gate.db`; folder `/var/lib/devgate` dibuat otomatis oleh systemd lewat `StateDirectory=devgate`).
- `projects_root`: folder yang berisi subfolder project (mis. `/home/dev/projects`).
- `exclude_dirs`: subfolder yang dilewati dari daftar project (bawaan `[".wt"]`).
- `port_min`, `port_max`, `blocklist`: rentang port (bawaan `3000`–`9999`) dan port terblokir. Port `listen` milik gate sendiri (`8787`) otomatis ikut diblokir.

---

## 5. Pasang konfigurasi nginx

Salin contoh konfigurasi dan sesuaikan domain serta path sertifikat:

```bash
sudo cp deploy/nginx.conf.example /etc/nginx/sites-available/devgate
sudo nano /etc/nginx/sites-available/devgate
sudo ln -s /etc/nginx/sites-available/devgate /etc/nginx/sites-enabled/devgate
```

Uji sintaks sebelum memuat ulang nginx:

```bash
sudo nginx -t
sudo systemctl reload nginx
```

Pastikan `nginx -t` bersih tanpa error. Log akses untuk host dev ditulis ke `/var/log/nginx/devgate-dev.access.log` memakai format tanpa query (`devgate_no_query`), sehingga token `?t=` tidak tercatat.

---

## 6. Aktifkan service systemd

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

## 7. Aturan bind server dev (WAJIB `127.0.0.1`)

Dev Gate **hanya** menampilkan dan mem-proxy server yang listen di `127.0.0.1`:

- Server yang bind ke `0.0.0.0` atau `::1` **diblokir** (tampil sebagai status **bind terblokir**, tidak bisa dibuka atau dibagikan, dan akses langsung membalas `401`).
- Alasannya: `0.0.0.0` bisa terbuka langsung lewat port forwarding tanpa melewati gate, sedangkan `::1` tidak terjangkau oleh `proxy_pass http://127.0.0.1:$port`.
- Saat menjalankan project dari UI, gate otomatis menyuntikkan environment variable `HOST=127.0.0.1` dan `PORT=<port tetap project>`. Bila server dev tidak otomatis menghormati env tersebut, berikan argumen bind secara eksplisit (mis. lewat script project atau custom command).

---

## 8. Catatan per framework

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

## 9. Peringatan keamanan

- **Sesi pemilik sangat berkuasa:** sesi login di `gate.domainmu.com` bisa menjalankan dan menghentikan server project di VPS (meski menambah/mengubah/menghapus custom command tetap meminta password ulang). Gunakan password kuat, jaga aplikasi TOTP, dan logout bila memakai perangkat bersama.
- **Link bagikan memberi akses penuh ke app dev:** penerima link bisa mengakses seluruh aplikasi dev tersebut, termasuk panel admin, debug toolbar, atau halaman tanpa autentikasi di mode development. **Jangan bagikan link ke orang yang tidak dipercaya**, dan segera klik **Cabut** bila link sudah tidak diperlukan.
- **Lindungi `/etc/devgate/config.json`:** file ini berisi `password_hash` dan `totp_secret`; pastikan izinnya `600` dan jangan pernah dimasukkan ke git atau log.
- **IP klien (`CF-Connecting-IP`):** contoh nginx memakai modul `realip` (`set_real_ip_from` rentang Cloudflare + `real_ip_header CF-Connecting-IP`), sehingga header itu hanya dipercaya bila request benar-benar datang dari Cloudflare. Klien yang menjangkau VPS langsung tidak bisa memalsukan IP untuk menghindari batas percobaan login. Perbarui daftar rentang dari https://www.cloudflare.com/ips/ secara berkala. Tetap disarankan membatasi port 80/443 hanya untuk IP Cloudflare lewat firewall.
