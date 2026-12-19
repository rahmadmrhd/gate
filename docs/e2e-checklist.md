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
- [ ] Request ke API gate dengan header `Sec-Fetch-Site: cross-site` (mis. `curl -H 'Sec-Fetch-Site: cross-site' ...` dengan cookie pemilik) -> `403`; tanpa header atau `same-origin` -> normal.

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
- [ ] Buka link bagikan di browser lain / jendela incognito -> redirect `302` tanpa `?t=`, respons penukaran membawa `Referrer-Policy: no-referrer`, cookie `__Host-gate_s` host-only, app tampil.
- [ ] Salin cookie `__Host-gate_s` dari port A dan kirim ke host port B -> ditolak `401` polos.
- [ ] Buka link bagikan yang sama berulang kali di browser yang sudah punya cookie akses (mis. 25 kali) -> tetap `302` bersih tanpa `Set-Cookie` baru; sesi pertama (perangkat lain yang memakai link itu) tetap berfungsi.
- [ ] URL dengan lebih dari 4 parameter `t` berbentuk token (43 karakter) -> `401` polos di host dev, walau cookie sah dan walau salah satunya token Gate sah.
- [ ] Dua project A dan B berhenti, keduanya pernah memakai port X dan masing-masing punya link bagikan di X: klik **Cabut semua akses** pada baris A -> konfirmasi menyebut "(hanya link project A)"; link A mati, link B TETAP hidup (sampai dicabut dari baris B atau baris manual port X). Tidak ada port yang "dilewati": semua port tetap + riwayat A dicabut, tetapi hanya untuk link A.
- [ ] Link bagikan dibuat saat server dev berjalan dari luar folder project (mis. cwd di `/srv/...` lewat symlink atau build di tempat lain) tetapi dijalankan dari UI Gate (project X): hentikan project, klik **Cabut semua akses** pada baris X -> link itu mati (dikenali lewat nama project yang tercatat di link). Link LAMA (dibuat sebelum kolom nama project ada) atau link server manual dengan cwd di luar folder project TIDAK tercabut dari baris project (batasan diketahui). Saat server berhenti baris manual TIDAK ada; jalur cabutnya: link bagikan -> tombol **Cabut** di daftar "Link aktif"; link owner (tidak ada di daftar) -> pakai baris manual port itu saat server listen lagi, tetapi baris manual hanya ada bila server di port itu dijalankan di luar Gate atau bukan port utama project yang berjalan (bila folder dijalankan dari Gate dan listen di port itu, port tampil sebagai baris PROJECT dan link lama ber-nama lain tidak tercabut dari sana); selain itu tunggu kedaluwarsa 24 jam atau `gate revoke-all`.
- [ ] Project A `blocked` (listen hanya di `0.0.0.0` atau `::1` port 5173) dan proses lain B (bukan project A) listen di `127.0.0.1:5173`: buat link bagikan di 5173 -> di database `project_name` link itu BUKAN A: kosong bila B server MANUAL (tidak dijalankan dari Gate) dengan cwd di LUAR folder project mana pun, bernama C bila cwd B di folder project C; bila B dijalankan dari Gate (project B), namanya B (pemilik lewat grup proses); **Cabut semua akses** pada baris A tidak mencabut link itu. Project multi-port (listen di 3000 dan 4000, cwd di luar folder): link di port kedua tercatat `project_name` = nama project.
- [ ] Batasan nama folder (V7, perilaku tidak diubah): buat link bagikan di project X, hentikan, lalu GANTI NAMA folder X -> **Cabut semua akses** dari baris project mana pun tidak mencabut link itu (cabut lewat daftar "Link aktif" atau `gate revoke-all`). Link `owner` (tak ada di daftar): dicabut lewat baris manual port itu saat server listen lagi, tetapi baris manual hanya ada bila server di port itu dijalankan di luar Gate atau bukan port utama project yang berjalan (bila folder dijalankan dari Gate dan listen di port itu, port tampil sebagai baris PROJECT dan link lama ber-nama lain tidak tercabut dari sana); selain itu tunggu kedaluwarsa 24 jam atau `gate revoke-all`. Uji juga: jalankan folder baru Y dari Gate di port itu -> port tampil sebagai baris project Y dan link ber-nama X TIDAK tercabut dari sana. Sebaliknya folder BARU bernama X (project lama sudah berhenti, port sama) -> **Cabut semua akses** di barisnya mencabut link di port itu yang `project_name`-nya X ATAU cwd-nya di jalur folder X (link ber-`project_name` kosong ikut lewat cwd).
- [ ] Klik **Cabut semua akses** pada project yang tidak punya link aktif di port-portnya -> pesan netral "Tidak ada akses aktif untuk dicabut." (bukan "dicabut").
- [ ] Sesi pemilik habis (hapus cookie `gate_owner`) saat dialog Bagikan terbuka atau sesudah klik **Cabut**: layar login tampil bersih, tanpa pesan sisa dan tanpa dialog terbuka di atasnya. Sama untuk dialog **Perintah custom**: sesi habis -> layar login (`401`), sedangkan password salah -> pesan "password salah" di dalam dialog (`403`, tidak keluar ke login).
- [ ] Aksi yang selesai SESUDAH sesi habis (klik **Cabut semua akses**, Jalankan/Stop/Restart, atau **Buat link** lalu logout sebelum respons tiba): layar login tetap bersih (tanpa pesan sukses/galat dan tanpa refresh yang membuka UI lagi).
- [ ] Klik **Buka** pada sebuah port, tahan respons `/api/open` (throttling DevTools) lalu logout/hapus cookie `gate_owner` sebelum respons tiba, lalu lepaskan: respons SUKSES tiba sesudah logout -> tab kosong yang dibuka saat klik tertutup, URL-nya tidak dibuka, layar login bersih tanpa pesan.
- [ ] Aksi lambat dari sesi LAMA (mis. **Buka**, **Cabut** link, Jalankan/Stop, atau simpan perintah custom; tahan responsnya lewat throttling DevTools) lalu sesi habis dan pemilik login lagi sebelum respons 401 tiba: sesi yang baru TIDAK tertutup dan tak ada pesan galat lama.
- [ ] Project B mulai listen di port X yang ada di riwayat project A (data daftar sudah beberapa detik tua) lalu pemilik menekan **Cabut semua akses** pada A -> hanya link A yang tercabut; link B tidak tersentuh (pencabutan per port DAN project, jadi data yang basi tidak berbahaya).
- [ ] Klik **Restart** pada project yang butuh beberapa detik untuk berhenti (mis. app yang menahan SIGTERM sampai ~5 dtk) -> UI tidak menampilkan "server tidak menjawab" selama proses sampai ~30 dtk; **Stop** serupa sampai ~15 dtk.
- [ ] (Otomatis di e2e) Token Gate yang disamarkan (`?%74=<token>`, `?t=<token dengan karakter ber-%XX>`) ditukar/dibersihkan lewat 302, tidak sampai ke app dev walau cookie sah.
- [ ] (Otomatis di `scripts/e2e-nginx.sh`) Atribut cookie akses `__Host-gate_s` (`Secure`, `Path=/`, tanpa `Domain`), `401` untuk lebih dari 4 parameter `t` berbentuk token, dan pemakaian ulang sesi tanpa `Set-Cookie` baru. Cukup diulang manual di browser bila ada keraguan.
- [ ] Upgrade dari `gate_s`: setelah mengikuti "Upgrade dari cookie `gate_s`" di `docs/INSTALL.md` (hapus `access_cookie` dari config; hentikan devgate, `gate revoke-all`, reload nginx, lalu start devgate), link bagikan lama tidak bisa dibuka lagi, log start tidak memuat peringatan `access_cookie memakai nama lama`, dan cookie yang diterbitkan bernama `__Host-gate_s`.
- [ ] Respons penukaran membawa `Set-Cookie: __Host-gate_s=...; Path=/; ... Secure` tanpa `Domain`; di DevTools cookie tersimpan. Cookie lama `gate_s` (bila ada) tidak berlaku (`401`).
- [ ] Project dengan port tetap yang kini masuk blocklist/di luar rentang, sementara port itu dipakai proses lain -> Start berhasil di port baru (log `port tetap project tidak lagi diizinkan`), bukan galat port dipakai. Port tetap yang sah tapi dipakai proses lain tetap galat "port dipakai".
- [ ] Klik **Cabut** pada link di UI -> muat ulang halaman di browser lain -> langsung `401` polos.
- [ ] Klik **Cabut semua akses** untuk satu port -> tab pemilik (`owner`) maupun browser penerima (`share`) pada port tersebut keduanya langsung `401` saat dimuat ulang.
- [ ] App yang mengabaikan env `PORT` (listen di port lain dari port tetap): buat link bagikan, hentikan project, klik **Cabut semua akses** pada baris project yang stopped -> konfirmasi menyebut KEDUA port (port tetap dan port listen yang tercatat), dan link bagikan tadi mati.
- [ ] Project running yang listen di DUA port (mis. 3000 dan 4000): port utama tampil di baris project, port kedua tampil sebagai baris tambahan bergaya "manual" (namanya dari folder kerja proses itu, `discover.DisplayName`, jadi bisa berbeda dari nama project) dengan tombol **Buka**, **Bagikan**, dan **Cabut semua akses** yang bekerja; tidak ada port yang tak punya baris.
- [ ] App yang mengabaikan env `PORT` dan listen di DUA port berbeda (atau pindah port antar restart): buat link di kedua port, hentikan project, klik **Cabut semua akses** -> konfirmasi menyebut semua port yang tercatat (port tetap + semua port listen, maksimum 8 terbaru), dan semua link mati.
- [ ] Project yang menjalankan proses lepas grup (`setsid ... &`) yang terus menulis ke stdout: setelah proses induk selesai (status `exited`) dan UI memuat ulang status beberapa kali, proses lepas itu tetap hidup dan log tetap mengalir. Tombol **Stop** aktif pada status `exited`; **Stop** (atau Start ulang project) melepas pipa log, sehingga proses lepas yang MASIH MENULIS ke stdout BISA ikut berhenti kena SIGPIPE/EPIPE pada tulisan berikutnya. Ini tidak dijamin: tergantung runtime proses itu (Python, atau program yang men-`trap`/mengabaikan PIPE, bisa tetap hidup), dan proses lepas yang diam (tidak menulis) tidak ikut berhenti. Stop hanya membunuh anggota grup proses, dan proses lepas bukan anggotanya: hentikan manual (`kill <pid>`) bila perlu.
- [ ] App dev yang memakai parameter `?t=<43 karakter acak>` miliknya sendiri (dengan cookie sah) -> halaman tetap termuat apa adanya (tidak di-redirect, tidak 401).
- [ ] Uji link kedaluwarsa (mundurkan `expires_at` di tabel `links` SQLite atau tunggu lewat 24 jam) -> muat ulang dengan cookie lama maupun akses URL `?t=` -> `401` polos.
- [ ] Uji port dipakai project lain: hentikan project A, jalankan project B dari folder berbeda di port yang sama -> muat ulang dengan cookie/link milik project A -> `401` polos (status dan badan identik dengan kasus tanpa cookie).

## 7. Keamanan log dan siklus hidup service

- [ ] Periksa `/var/log/nginx/devgate-dev.access.log` dan `/var/log/nginx/devgate-gate.access.log` setelah beberapa kali klik **Buka** dan **Bagikan** -> tidak ada `?t=` atau nilai token yang tercatat di log.
- [ ] Periksa `/var/log/nginx/devgate-dev.error.log` (level `crit`) dan `/var/log/nginx/error.log` setelah mematikan app dev lalu membuka link bagikan -> tidak ada baris `request: "GET /?t=..."` atau nilai token. (Konsekuensi yang diterima: galat upstream seperti `connect() failed` tidak tercatat di log host dev.)
- [ ] Buka `http://<port>-dev.domainmu.com/?t=XXXX` (bila "Always Use HTTPS" Cloudflare dimatikan sementara) -> `301` ke `https://` dengan header `Cache-Control: no-store` dan `Referrer-Policy: no-referrer`; log akses tanpa `?t=`.
- [ ] Jalankan `sudo systemctl restart devgate` saat ada project berjalan dari UI -> semua proses anak ikut berhenti (`KillMode=control-group`), dan sesi login pemilik di browser perlu login ulang.

## 8. Cache Cloudflare dan header respons host dev

- [ ] Cache Rule Cloudflare untuk `*-dev.domainmu.com` -> **Bypass cache** sudah ada dan aktif (Caching -> Cache Rules).
- [ ] Minta berkas statis dengan cookie sah, mis. `curl -sI -H 'Cookie: __Host-gate_s=...' https://<port>-dev.domainmu.com/app.js` dua kali berturut-turut -> `cf-cache-status` bukan `HIT` (biasanya `BYPASS` atau `DYNAMIC`), dan ada tepat satu header `Cloudflare-CDN-Cache-Control: no-store` (juga bila app dev mengirim header itu sendiri).
- [ ] Setelah langkah di atas, tanpa cookie (`curl -sI https://<port>-dev.domainmu.com/app.js`) -> `401`, bukan `200` dari cache.
- [ ] Cabut link yang barusan dipakai, lalu `curl -sI https://<port>-dev.domainmu.com/app.js` tanpa cookie -> tetap `401` (tidak ada salinan cache yang tersisa).
- [ ] Cookie akses tidak bocor ke app dev: jalankan app dev yang mencetak header `Cookie` yang diterimanya (mis. endpoint `/echo-cookie`), buka lewat link bagikan, lalu kirim `Cookie: a=1; __Host-gate_s=...; b=2` -> app hanya melihat `a=1; b=2`; cookie bernama mirip (`x__Host-gate_s`, `__Host-gate_s_x`) tetap diteruskan. (Bila `access_cookie` diubah, nama di `map` nginx harus ikut diubah.)
- [ ] Upload berkas sekitar 2 MB ke app dev lewat host dev (dengan cookie sah) -> tidak dibalas `413` oleh nginx (batas `client_max_body_size` 100m).
- [ ] POST besar (mis. 2 MB) ke host dev TANPA cookie -> `401` polos (`unauthorized`, `text/plain`), dan tidak ada file sementara besar di `client_body_temp_path` (otomatis diuji `scripts/e2e-nginx.sh`).
- [ ] GET dengan body TANPA cookie (mis. `curl -X GET --data-binary @2mb.bin` dan varian `-H 'Transfer-Encoding: chunked'`) -> `401` polos, dan tidak ada file sementara besar di `client_body_temp_path` (otomatis diuji `scripts/e2e-nginx.sh`). HTTP/2 tanpa `Content-Length` boleh dibalas `413` (batasan diketahui).
- [ ] Cookie dengan spasi sebelum `=` (`Cookie: a=1; __Host-gate_s =X; b=2`) tetap dibuang dari request ke app dev (app hanya melihat `a=1; b=2`), dan dua cookie akses yang salah satunya bernama `__Host-gate_s ` (spasi) tetap ditolak `401`.
- [ ] Dua cookie akses lewat curl (`curl -sI -H 'Cookie: __Host-gate_s=A; __Host-gate_s=B' https://<port>-dev.domainmu.com/`) -> `401`. Browser tidak bisa mengirim dua cookie ini karena menolak cookie `__Host-` ber-`Domain` induk; pemeriksaan ganda hanya lapis tambahan (juga bila `access_cookie` diganti ke nama tanpa awalan itu).
- [ ] Catch-all `default_server`: `curl -s -H 'Host: 0-dev.domainmu.com' http://127.0.0.1/` dari VPS -> koneksi ditutup tanpa jawaban (`Empty reply`); handshake TLS ke nama acak ditolak; `/etc/nginx/sites-enabled/default` sudah dihapus (lihat `docs/INSTALL.md`, langkah 7); bila IPv6 dipakai, `curl -6` ke nama acak juga ditolak.
- [ ] IPv6: bila ada record `AAAA`, `curl -6 -sI https://gate.domainmu.com/` dan host dev merespons dari blok Gate (bukan vhost default), dan nginx sudah `listen [::]`. Bila tidak ada IPv6, pastikan tidak ada record `AAAA`.
- [ ] Firewall VPS: port 80/443 hanya menerima rentang IP Cloudflare; `curl --resolve gate.domainmu.com:443:<IP-VPS> https://gate.domainmu.com/` dari luar rentang itu -> koneksi ditolak atau timeout.

## 9. Batasan yang diketahui (bukan kegagalan uji)

- **WebSocket yang sudah terbuka tidak terputus saat link dicabut atau kedaluwarsa.** Auth hanya dicek saat request upgrade, jadi koneksi yang sudah tersambung (HMR, dll.) tetap hidup sampai ditutup sendiri. Uji untuk memastikan perilakunya: buka halaman dengan HMR lewat link bagikan, cabut link -> koneksi lama masih jalan, tetapi muat ulang halaman atau buka koneksi baru -> `401`. Ini batasan yang didokumentasikan, bukan kegagalan (keputusan pemilik produk 2026-12-19: koneksi lama hidup sampai ditutup klien, sambungan baru ditolak).
