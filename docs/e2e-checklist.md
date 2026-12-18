# Checklist Uji Manual End-to-End (E2E)

Checklist ini untuk memverifikasi Dev Gate secara nyata bersama nginx, Cloudflare, dan systemd setelah pemasangan (lihat `docs/INSTALL.md`).

## 1. Validasi konfigurasi dan layanan

- [ ] `sudo nginx -t` lolos tanpa error (dan `sudo systemctl reload nginx` sukses).
- [ ] `sudo systemctl status devgate` menunjukkan `active (running)` dengan user dev yang benar.
- [ ] Auth service hanya listen di `127.0.0.1:8787` (`ss -ltnp | grep 8787` tidak menampilkan `0.0.0.0` atau `::`).

## 2. Login pemilik dan 2FA TOTP

- [ ] Buka `https://gate.domainmu.com` -> halaman login tampil; request API tanpa login membalas `401`.
- [ ] Login dengan password salah atau kode TOTP salah -> ditolak (pesan error tidak membocorkan mana yang salah).
- [ ] Login 5 kali gagal berturut-turut -> percobaan ke-6 terkena rate limit walau kredensial benar.
- [ ] Login dengan password + kode TOTP benar -> berhasil masuk ke UI gate; cookie `gate_owner` memiliki atribut `HttpOnly`, `Secure`, `SameSite=Lax`, tanpa atribut `Domain`.
- [ ] Logout lalu coba login ulang memakai kode TOTP yang sama persis di jendela 30 detik yang sama -> ditolak (anti-replay).

## 3. Daftar folder, deteksi port, dan aturan bind

- [ ] Semua subfolder langsung di `projects_root` tampil di UI; folder tersembunyi (diawali `.`) dan folder di `exclude_dirs` (mis. `.wt`) tidak tampil.
- [ ] Jalankan satu server manual di terminal pada `127.0.0.1:3xxx` (di luar `projects_root`) -> tampil di daftar sebagai listener aktif.
- [ ] Jalankan satu server manual pada `0.0.0.0:3xxx` atau `[::1]:3xxx` -> **tidak** tampil sebagai project yang bisa dibuka/dibagikan; akses langsung ke `https://3xxx-dev.domainmu.com/` membalas `401` polos.
- [ ] Port terblokir (mis. `5432`, `22`, `8787`) dan port di luar rentang (`port_min`–`port_max`) tidak tampil; akses langsung ke `<port>-dev.domainmu.com` membalas `401` polos yang sama dengan port mati.

## 4. Menjalankan, membuka, log, dan menghentikan project dari UI

- [ ] Jalankan project Node (mis. Vite/Next) dari UI -> status berubah `starting` -> `running` (tombol **Buka** aktif hanya saat `running`).
- [ ] Jalankan project Laravel (`php artisan serve`) dan/atau project Go dari UI -> status menjadi `running`.
- [ ] Klik **Log** pada project yang berjalan -> log mengalir langsung lewat SSE (tanpa buffering tertahan) dan menampilkan baris riwayat sebelumnya.
- [ ] Klik **Buka** -> tab baru terbuka ke `https://<port>-dev.domainmu.com/?t=...`, langsung redirect `302` ke URL bersih tanpa `?t=`, app tampil normal.
- [ ] Uji WebSocket / HMR (ubah satu file pada project Vite/Next lalu lihat pembaruan otomatis di browser) -> WebSocket terhubung tanpa error.
- [ ] Klik **Restart** -> project berhenti lalu jalan lagi pada **port tetap yang sama** (link bagikan yang sudah dibuat sebelumnya tetap berfungsi).
- [ ] Klik **Stop** pada project yang memicu proses anak (mis. `npm run dev` -> node/vite) -> seluruh grup proses mati (`ps -ef` / `ss -ltnp` tidak menyisakan proses anak yang masih listen).
- [ ] Jalankan project yang bind ke `0.0.0.0` dari UI -> status tampil **"bind terblokir"** dan tidak bisa dibuka atau dibagikan.

## 5. Custom command (verifikasi password ulang)

- [ ] Tambah custom command tanpa mengisi password atau dengan password salah -> ditolak.
- [ ] Tambah custom command dengan password benar -> berhasil tersimpan dan muncul di daftar perintah project.
- [ ] Jalankan custom command dari UI -> berjalan tanpa meminta password lagi.
- [ ] Ubah dan hapus custom command tanpa/salah password -> ditolak; dengan password benar -> berhasil.

## 6. Link bagikan, pencabutan, dan isolasi akses

- [ ] Klik **Bagikan** -> dialog menampilkan peringatan bahwa penerima link mendapat akses penuh ke app dev.
- [ ] Buka link bagikan di browser lain / jendela incognito -> redirect `302` tanpa `?t=`, respons penukaran membawa `Referrer-Policy: no-referrer`, cookie `gate_s` host-only, app tampil.
- [ ] Salin cookie `gate_s` dari port A dan kirim ke host port B -> ditolak `401` polos.
- [ ] Klik **Cabut** pada link di UI -> muat ulang halaman di browser lain -> langsung `401` polos.
- [ ] Klik **Cabut semua akses** untuk satu port -> tab pemilik (`owner`) maupun browser penerima (`share`) pada port tersebut keduanya langsung `401` saat dimuat ulang.
- [ ] Uji link kedaluwarsa (mundurkan `expires_at` di tabel `links` SQLite atau tunggu lewat 24 jam) -> muat ulang dengan cookie lama maupun akses URL `?t=` -> `401` polos.
- [ ] Uji port dipakai project lain: hentikan project A, jalankan project B dari folder berbeda di port yang sama -> muat ulang dengan cookie/link milik project A -> `401` polos (status dan badan identik dengan kasus tanpa cookie).

## 7. Keamanan log dan siklus hidup service

- [ ] Periksa `/var/log/nginx/devgate-dev.access.log` setelah beberapa kali klik **Buka** dan **Bagikan** -> tidak ada `?t=` atau nilai token yang tercatat di log.
- [ ] Jalankan `sudo systemctl restart devgate` saat ada project berjalan dari UI -> semua proses anak ikut berhenti (`KillMode=control-group`), dan sesi login pemilik di browser perlu login ulang.
