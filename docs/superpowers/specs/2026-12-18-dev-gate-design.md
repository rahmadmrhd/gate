# Dev Gate: desain

Tanggal: 2026-12-18. Status: desain disetujui pemilik produk (2026-12-18); implementasi selesai, sedang di tahap review akhir.

## Maksud dan alasan

Pemilik mengembangkan website langsung di VPS (VPS NAT, port forwarding, DNS Cloudflare, nginx).
Server dev hanya terdengar di localhost VPS, sehingga tidak bisa dibuka dari PC. Mendaftarkan DNS
baru dan membuat site nginx baru untuk setiap project dinilai repot.

Dev Gate adalah satu halaman web yang menampilkan daftar server yang sedang jalan di VPS. Pemilik
mengklik satu entri untuk membukanya dari PC. Pemilik juga bisa membuat link yang dibagikan ke orang
lain (klien, rekan), berlaku 24 jam dan bisa dicabut kapan saja.

## Tujuan

- Project baru langsung bisa dibuka tanpa menambah DNS atau site nginx.
- Halaman daftar otomatis dari port yang sedang listen, dengan nama project.
- Share link per project, berlaku 24 jam, bisa dicabut kapan saja (efek pada request berikutnya).
- Websocket dan HMR (Vite, Next, dll.) berfungsi.
- Gate membaca seluruh folder projects dan bisa menjalankan/menghentikan server project dari UI,
  tanpa pemilik masuk terminal (ditambahkan 2026-12-18).

## Bukan tujuan

- Tidak ada akun pengguna atau izin per orang. Hanya satu pemilik.
- Tidak mengelola proses di luar folder projects (hanya yang dijalankan gate yang bisa dihentikan
  gate). Diubah 2026-12-18: sebelumnya gate sama sekali tidak menjalankan proses (lihat "Manajer
  project").
- Tidak mengelola HTTPS di dalam project (project cukup HTTP di localhost).
- Tidak merekam isi traffic.

## Anti-tujuan (dianggap gagal walau secara teknis jalan)

- Database, panel admin, SSH, atau port sistem terbuka lewat proxy.
- Token link bocor lewat URL yang tersimpan, `Referer`, atau log.
- Link yang sudah dicabut masih bisa dipakai.
- Browser (atau sesi pemilik yang bocor) bisa menjalankan perintah sembarang di VPS tanpa
  password ulang.

## Batasan

- VPS NAT: hanya port yang diforward yang terjangkau dari luar. Gate memakai 80/443 lewat nginx
  yang sudah ada.
- DNS Cloudflare. Record DNS wildcard harus satu label penuh (`*.domainmu.com`); bentuk `*-dev`
  tidak sah.
- Satu pemilik, trafik kecil.

## Pendekatan yang dipertimbangkan

| | Pendekatan | Catatan |
|---|---|---|
| **A** | nginx wildcard + auth service kecil + SQLite | **Dipilih pemilik.** nginx menangani proxy dan websocket. |
| B | Satu program jadi proxy penuh | Harus menulis sendiri websocket/streaming; rawan bug. |
| C | Pindah ke Caddy + `forward_auth` | Mengganti nginx yang sudah ada tanpa manfaat baru. |
| D | Cloudflare Tunnel + Access tanpa kode | Tidak ada daftar klik otomatis; share/cabut manual di dashboard. |

## Desain (pendekatan A)

### Alur

```
PC ──HTTPS──> Cloudflare ──> nginx (VPS)
                              ├─ gate.domainmu.com        ──> auth service (UI gate + API)
                              └─ PORT-dev.domainmu.com    ──auth_request──> auth service (cek cookie)
                                                          ──proxy_pass──> 127.0.0.1:PORT
```

### Hostname dan DNS (keputusan pembangun-dapat-ubah, usulan saya)

- Satu record Cloudflare: `*.domainmu.com` -> IP VPS (record eksplisit lain tetap menang).
- Gate di `gate.domainmu.com`. Project di `PORT-dev.domainmu.com` (satu tingkat, supaya masuk
  Universal SSL Cloudflare).
- nginx: `server_name ~^(?<port>\d+)-dev\.domainmu\.com$;` lalu `proxy_pass http://127.0.0.1:$port;`
  (literal IP, tidak butuh `resolver`). Sertifikat origin: Cloudflare Origin CA wildcard.
- nginx tidak pernah memakai port dari header yang dikirim klien; port hanya dari nama host.

### Auth service (satu program, hanya listen di 127.0.0.1)

Bahasa: **Go**, satu binary, SQLite lewat driver pure-Go (keputusan saya, bukan dari pemilik).
Tugasnya:

1. **Halaman gate** (`gate.domainmu.com`): login pemilik, daftar project, tombol Buka, Bagikan,
   daftar link aktif dengan tombol Cabut.
2. **Login pemilik:** satu password (hash argon2id di file konfigurasi) **plus kode TOTP** (lihat
   "Manajer project"), cookie sesi `HttpOnly`,
   `Secure`, `SameSite=Lax`, host `gate.domainmu.com`. Batas percobaan login per IP. (keputusan saya)
3. **Deteksi project:** baca socket TCP yang listen (`ss -ltnp` atau `/proc/net/tcp`), petakan ke
   proses, nama project = nama folder kerja (`/proc/<pid>/cwd`). Hanya port dalam rentang yang
   diizinkan (bawaan 3000-9999, bisa diatur), kecuali port gate sendiri dan daftar blokir.
4. **Endpoint `auth_request`:** menerima request dari nginx (host asli lewat header yang dipasang
   nginx), memeriksa cookie akses, mengembalikan 204 atau 401.
5. **Penukaran token:** request ke `PORT-dev…/?t=<token>` yang valid -> pasang cookie akses
   (host-only, tanpa atribut `Domain`) -> redirect ke URL tanpa `?t=`.

### Model data (SQLite)

- `links`: `id`, `port`, `project` (folder kerja proses saat link dibuat), `project_name` (nama folder project runner pemilik
  listener saat link dibuat, putaran 18-19; `''` bila tak diketahui: server manual, link yang dibuat sebelum kolom ada;
  dipakai pencabutan dari baris project; migrasi `ALTER TABLE ... ADD COLUMN` otomatis dan idempoten di `store.Open`,
  link lama berisi `''`), `label`, `token_hash` (SHA-256 dari token acak 32 byte), `kind`
  (`share` | `owner`), `created_at`, `expires_at` (= dibuat + 24 jam), `token_expires_at` (batas
  penukaran token: 60 detik untuk `owner`, sama dengan `expires_at` untuk `share`), `token_used_at`
  (diisi saat token sekali pakai ditukar; penukaran atomik lewat satu `UPDATE ... WHERE
  token_used_at IS NULL`), `revoked_at`. Waktu disimpan sebagai UTC unix detik.
- `sessions`: `id` (acak, hanya hash disimpan), `link_id`, `expires_at`.
- `project_ports`: `project` (unik), `port` (unik); port tetap per project (lihat "Port tetap per project").
- `project_listen_history`: `project` + `port` (kunci gabungan, port tidak unik antar project), `seen` (urutan
  per project); maksimum 8 port terbaru per project. Isinya port listen sah yang BEDA dari port tetap, dicatat
  saat app mengabaikan env `PORT` (lihat "Putaran perbaikan 2", butir 1, "Putaran perbaikan 3", butir 2, dan
  "Putaran perbaikan 4" dan "5" untuk aturan pencatatan: semua listener sah dicatat termasuk saat port
  tetap juga listen; dicatat ulang tiap 5 menit selama masih listen, dan SEMUA yang masih listen dicatat
  ulang begitu ada port baru; port yang ditampilkan dicatat paling akhir; entri "sudah dicatat" milik port
  yang tidak listen pada suatu poll dibuang (port yang tergeser lalu kembali dicatat segera); gagal menulis
  ke DB menunda SEMUA percobaan berikutnya 30 detik per proses, jeda ini tidak ikut terhapus oleh
  pembuangan entri tadi).
  Menggantikan tabel lama `project_listen_ports` (satu port per project); `store.Open` memigrasikan isinya
  dan membuang tabel lama (idempoten).
- Token adalah string acak, **bukan** HMAC, karena pencabutan butuh database.

### Aturan akses

- Cookie akses hanya berlaku untuk host yang menerbitkannya dan hanya bila `link.port` sama dengan
  port di nama host.
- Setiap request (termasuk upgrade websocket) diperiksa: sesi ada, belum kedaluwarsa, link belum
  dicabut, dan folder kerja proses yang kini listen di port itu sama dengan `links.project`. Bila
  berbeda (port dipakai project lain) atau proses tidak terbaca, akses ditolak dengan 401 polos. Mencabut link menandai `revoked_at`, dan sesi turunannya langsung tidak valid. **Batasan yang didokumentasikan (keputusan
  pemilik 2026-12-19):** websocket yang SUDAH terbuka saat link dicabut tetap hidup sampai ditutup klien (auth
  hanya diperiksa saat upgrade); sambungan baru ditolak.
- Klik "Buka" oleh pemilik membuat link `kind=owner` dengan token sekali pakai berumur 60 detik,
  lalu membuka tab baru ke URL penukaran. Cookie akses yang dihasilkan berlaku 24 jam.
- Link `share` bisa dibuka berkali-kali (beberapa perangkat) sampai `expires_at` atau dicabut.
- Satu link menyimpan paling banyak **20 sesi** (yang tertua dibuang saat sesi ke-21 dibuat). Agar pengunjung
  yang membuka ulang link bagikan tidak menghabiskan jatah itu, request penukaran (`/exchange`) yang membawa
  cookie akses yang masih sah untuk link dan port yang sama **tidak membuat sesi baru**: cukup dialihkan
  (302) ke URL bersih, tanpa `Set-Cookie`, dan umur sesi tidak diperpanjang (jadi tak pernah melewati
  `expires_at` link). Cookie ngawur, kosong, atau milik link lain tetap menghasilkan sesi baru (keputusan
  pemilik 2026-12-19; lihat "Putaran perbaikan 9").
- Respons untuk host tanpa akses selalu sama (401 polos) baik port itu hidup maupun tidak, supaya
  tidak bisa dipakai untuk memindai port.

### Detail yang diputuskan setelah review (semua keputusan saya, bukan dari pemilik)

- **nginx dan penukaran token:** `location /` di host `PORT-dev` memakai `auth_request /_auth`.
  nginx memasang `X-Forwarded-Host: $host` dan `X-Original-URI: $request_uri`; header `Cookie`
  asli ikut diteruskan ke auth service. Bila `auth_request` menjawab 401, `error_page 401 =
  @exchange` meneruskan request ke endpoint `/exchange` di auth service. Bila ada `?t=` yang valid,
  service memasang cookie dan membalas 302 ke URL tanpa `?t=`; bila tidak valid, 401 polos.
- **Umur sesi:** `sessions.expires_at` = `min(sekarang + 24 jam, links.expires_at)`. Cookie dari
  penukaran pada jam ke-23 tidak hidup melewati jam ke-24 link.
- **Link `owner`:** tidak muncul di daftar link bagikan. "Cabut semua akses" mencabut link `share` dan
  `owner`: tombol di baris project hanya mencabut link milik project itu di port-portnya (per port DAN project,
  putaran 17-18); tombol di baris manual mencabut semua link di port itu. Link mencatat jalur cwd penuh dan (sejak
  putaran 18) nama folder project runner bila diketahui saat dibuat.
- **Hak akses deteksi:** auth service berjalan sebagai user yang sama dengan project dev. Proses
  milik user lain tetap tampil (dari `ss`), tanpa nama project bila `cwd` tidak terbaca.
- **Daftar blokir bawaan:** 22, 25, 80, 443, 3306, 5432, 6379, 11211, 27017, 9200, dan port gate.
  **Diubah 2026-12-18 atas keputusan pemilik produk:** port yang bind ke `::1` atau `0.0.0.0`
  diblokir: tidak muncul di daftar dan tidak bisa diakses lewat proxy (401 polos). Hanya port yang
  bind ke `127.0.0.1` yang tampil dan bisa diproxy. Alasan: `0.0.0.0` bisa terjangkau langsung
  lewat port forwarding tanpa gate, dan `::1` tidak terjangkau oleh `proxy_pass` ke `127.0.0.1`.
  Konsekuensi: server dev harus dijalankan dengan bind `127.0.0.1` (mis. Vite `--host 127.0.0.1`).
- **Password pemilik:** subcommand `gate hash-password` mencetak hash argon2id untuk file
  konfigurasi. Lupa password: jalankan lagi subcommand itu dan ganti hash.
- **Pemasangan:** nama domain, nama gate, dan sertifikat origin ditulis sebagai placeholder di
  dokumen pemasangan; pemilik mengisinya saat memasang.

### Keputusan pemilik produk

- **2026-12-18, disetujui pemilik produk:** link terikat ke port **dan** nama project (folder kerja).
  Alasan: mencegah penerima link melihat project lain bila port dipakai ulang. Konsekuensi yang
  diterima: link mati bila project dijalankan ulang dari folder lain.
- **2026-12-18, disetujui pemilik produk:** gate membaca seluruh folder projects, mendeteksi
  perintah otomatis dari file penanda (composer, package.json, Go, Rust, dll.), dan bisa
  menjalankan serta menghentikan server dari UI. Custom command boleh dibuat dari UI **dengan
  password diminta ulang** setiap membuat/mengubah/menghapus. Alasan: pemilik tidak mau masuk
  terminal; password ulang mencegah sesi bocor menanam perintah.

### Manajer project (ditambahkan 2026-12-18; detail saya, bukan dari pemilik)

- **Folder:** konfigurasi `ProjectsRoot`; subfolder langsung (kedalaman 1, tanpa folder
  tersembunyi) dianggap project. Konfigurasi `ExcludeDirs` (bawaan `[".wt"]`, diputuskan pemilik
  2026-12-18: `~/projects/.wt` adalah folder worktree T3 Code) dikecualikan dari pemindaian
  walau namanya tidak diawali titik. Path hasil `EvalSymlinks` harus tetap di dalam `ProjectsRoot`.
- **Deteksi perintah** (dibaca ulang tiap permintaan, tidak di-cache): `package.json` (script
  `dev`, `start`, `serve`, `preview`; runner dari lockfile: `bun`, `pnpm`, `yarn`, else `npm`),
  `composer.json` (script `dev`/`serve`) dan `artisan` (`php artisan serve`), `go.mod`
  (`go run .`), `Cargo.toml` (`cargo run`), `manage.py` (`python manage.py runserver`),
  `pyproject.toml` (script `dev`/`serve`), `bin/rails` (`bin/rails server`). Perintah terdeteksi
  dijalankan sebagai argv (tanpa shell).
- **Custom command:** string shell yang dijalankan lewat `sh -c` di folder project, disimpan di
  SQLite (`custom_commands`). Membuat/mengubah/menghapus meminta `password` di body dan
  diverifikasi (batas percobaan sama dengan login). Menjalankan tidak meminta password.
- **API tidak pernah menerima teks perintah untuk dijalankan:** hanya nama folder (harus ada di
  hasil pemindaian) dan ID perintah (terdeteksi atau custom).
- **Proses:** grup proses sendiri; env `PORT` (port bebas dalam rentang) dan `HOST=127.0.0.1`
  sebagai petunjuk; cwd = folder project. Port sebenarnya dibaca dari listener milik grup
  proses itu. Bila yang listen hanya `0.0.0.0`/`::1`, status "bind terblokir" dengan petunjuk
  (tidak dibuka). Stop = `SIGTERM` ke grup, `SIGKILL` setelah 5 detik. Log 1000 baris terakhir di
  memori. Maksimum 8 project berjalan bersamaan (konfigurasi). Restart gate menghentikan semua
  proses anak (systemd `KillMode=control-group`); status tidak dipulihkan.
- **Daftar di UI:** semua folder project (status stopped/starting/running/exited) ditambah
  listener `127.0.0.1` di luar folder projects (mis. yang dijalankan manual lewat terminal), DAN listener
  `127.0.0.1` kedua milik project yang sedang running (bukan `Status.Port`): ia tampil sebagai baris tambahan
  bergaya "manual" yang bisa Buka/Bagikan/Cabut (namanya dari folder kerja proses, `discover.DisplayName`,
  bukan nama project di daftar folder; lihat "Putaran perbaikan 6", butir 1 dan "Putaran perbaikan 7").
- **Audit:** start, stop, dan perubahan custom command ditulis ke log service (journal).
- **Port tetap per project (ditambahkan 2026-12-18, disetujui pemilik):** port pertama yang dipilih
  untuk sebuah folder disimpan di SQLite (`project_ports`) dan dipakai di setiap start, supaya
  link bagikan tidak mati setelah restart. Bila port sah itu sedang dipakai proses lain saat start,
  start gagal dengan pesan jelas (port tidak berpindah diam-diam). Port tetap yang tidak sah lagi
  (blocklist/di luar rentang) tidak pernah dipakai ulang: diganti port baru walau sedang dipakai proses
  lain (keputusan pemilik 2026-12-19; lihat "Putaran perbaikan 9").
- **Restart dan log langsung (disetujui pemilik 2026-12-18):** tombol Restart (= Stop lalu Start
  dengan perintah yang sama). Log mengalir lewat SSE (`text/event-stream`); isi awal = 1000 baris
  terakhir.
- **Tombol Buka menunggu siap (disetujui pemilik 2026-12-18):** Buka aktif hanya saat status
  `running` (listener `127.0.0.1` ada). Bila 120 detik setelah start belum ada listener, status
  tetap `starting` dengan catatan "belum listen setelah 120 detik" (proses tidak dibunuh).
- **2FA TOTP pemilik (disetujui pemilik 2026-12-18):** login = password + kode 6 digit (RFC 6238,
  SHA-1, 30 detik, toleransi ±1 langkah, kode dalam langkah yang sama tidak bisa dipakai dua kali).
  Secret (base32) ada di config, dibuat lewat `gate totp-setup` yang mencetak secret dan URI
  `otpauth://`. Verifikasi ulang password untuk custom command tetap hanya password (tanpa TOTP).
  Percobaan kode salah memakai batas yang sama dengan percobaan password.

### Catatan implementasi (ditambahkan 2026-12-18, keputusan saya)

- **Token sekali pakai ditentukan jenis link:** `RedeemToken` tidak menerima parameter dari pemanggil;
  link `owner` otomatis sekali pakai dan `share` boleh berkali-kali sampai kedaluwarsa. Alasan:
  pemanggil tidak tahu jenis link sebelum menukarnya, sehingga parameter bisa melewati batas satu kali.
- **`Exchange` dan `Authorize`** memeriksa ulang bahwa port masih diizinkan (daftar blokir bisa
  berubah setelah link dibuat).
- **`projects.Resolve` wajib menerima `exclude`** (bukan opsional), supaya folder `.wt` tidak lolos
  karena pemanggil lupa mengisinya.
- **Perintah Python dari `pyproject.toml`** (tebakan, menunggu konfirmasi pemilik): `uv run <script>`
  untuk `[project.scripts]` dan `poetry run <script>` untuk `[tool.poetry.scripts]`.
- **IP klien di belakang Cloudflare:** nginx memakai modul `realip` (`set_real_ip_from` rentang
  Cloudflare, `real_ip_header CF-Connecting-IP`) dan meneruskan `X-Real-IP $remote_addr`. Header
  `CF-Connecting-IP` tidak pernah dipercaya langsung, supaya klien yang menjangkau origin tidak bisa
  memalsukan IP dan menghindari batas percobaan login.
- **Putaran perbaikan setelah review (2026-12-18, keputusan saya):**
  - Status project dihitung dari grup proses (bukan hanya proses induk); Stop/Restart tidak terpotong
    context request; log punya batas baris dan byte.
  - Port tetap tersimpan yang ternyata tidak sah (masuk blocklist/di luar rentang) diganti port baru
    (juga bila sedang dipakai proses lain, putaran 9) dan dicatat lewat `slog.Warn`; konflik port antar project ditandai `store.ErrPortTaken`.
  - `Status.CommandID` dan `StatusAllWith` (satu kali scan `ss` per request, hasilnya dibagi dengan baris manual;
    putaran 13-14) dipakai `/api/folders`; Restart tanpa
    `commandId` memakai perintah terakhir (tetap divalidasi).
  - Sesi kedaluwarsa dibersihkan berkala (`PurgeExpired`, tiap jam) dan satu link maksimal 20 sesi (penukaran dengan cookie sah milik link yang sama memakai ulang sesi, putaran 9).
  - Langkah TOTP terakhir disimpan lewat `StepStore` supaya anti-replay bertahan setelah restart.
  - Argon2 dibatasi 2 slot paralel (timeout 2 detik) agar login tidak bisa menghabiskan memori;
    kunci rate limit IPv6 memakai /64. Config ketat: `DisallowUnknownFields`, `listen` wajib
    `127.0.0.1:<port>`, hash/secret divalidasi, blocklist pengguna digabung dengan bawaan.
  - Host berakhiran `-dev.<domain>` yang port-nya tidak sah dijawab 401 seragam; `/_auth` menolak
    parameter `t` yang dikenal sebagai token Gate (lihat "Putaran perbaikan 2", butir 8) walau cookie
    valid; SSE log memeriksa sesi tiap baris dan dibatasi 16 stream. Host `0-dev` tidak cocok regex
    nginx, jadi ditangkap blok catch-all (koneksi ditutup, `return 444`); sebelum catch-all dipasang ia
    jatuh ke blok gate (404 dari Gate).
  - nginx (diperjelas di putaran perbaikan 2): `Cache-Control: no-store` hanya dipasang di blok port 80
    (redirect yang membawa `?t=`). Blok host dev memakai `Cloudflare-CDN-Cache-Control: no-store`
    (header CDN, `Cache-Control` milik app tidak disentuh). Cookie `__Host-gate_s` dibuang dari header Cookie
    yang diteruskan ke app dev, tetapi HANYA kemunculan pertama; Go menolak (401) request yang membawa lebih dari
    satu cookie akses (lapis tambahan: browser menolak `__Host-` ber-`Domain` induk, jadi dua cookie hanya
    datang dari klien non-browser; lihat putaran 10 dan 12). `error_log` level
    `crit` di blok dev dan gate (token tidak bocor ke log), realip di `deploy/cloudflare-realip.conf`.
    Cache Rule Bypass di Cloudflare wajib (lihat INSTALL).
  - Batasan diketahui (keputusan pemilik 2026-12-19, putaran 12 butir K2): websocket yang sudah terbuka tetap
    hidup setelah link dicabut sampai ditutup klien; sambungan baru ditolak.
- **Uji nyata alur nginx + gate:** `scripts/e2e-nginx.sh` (tanpa TLS, tanpa websocket). Berjalan di CI
  (job `e2e`, masuk syarat job `ok`); tidak ada lagi flag `E2E_STRICT`.

#### Putaran perbaikan 2 (2026-12-18; keputusan implementer atas temuan review yang dikonfirmasi dua reviewer, bukan dari pemilik)

1. **"Cabut semua akses" tepat sasaran.** App boleh mengabaikan env `PORT` dan listen di port lain, dan
   link dibuat untuk port listen itu. Runner mencatat port listen sah yang BEDA dari port tetap ke
   `project_listen_history` (diubah di putaran 3, butir 2: beberapa port, bukan satu; aturan pencatatan
   disempurnakan di putaran 4 dan 5, lihat tabel `project_listen_history` di "Model data"). Saat project
   stopped/exited, `/api/folders` mengirim
   `ports` = port tetap + port listen yang tercatat (tanpa duplikat), SEMUANYA (aturan "lewati port yang kini dipakai
   proses lain" dari putaran 12/17 dihapus di putaran 18) dan UI mencabut `ports`; saat
   running/starting/blocked `ports` hanya port yang sedang dipakai. Per port DAN project (diubah putaran 17, K4;
   semula "per-port, bukan per-folder"): tombol di baris project hanya mencabut link yang kolom `links.project`-nya
   folder project itu atau subfoldernya, ATAU yang kolom `links.project_name`-nya nama folder project itu (putaran 18),
   pada port-port di `ports`; link project lain di port yang sama tidak tersentuh. Tombol di baris manual tetap per port (semua link di port itu). Nilai lama tidak dihapus saat app kembali ke port tetap,
   supaya link di port lama tetap bisa dicabut.
2. **PGID tidak didaur ulang diam-diam.** `pgid` dinolkan segera setelah proses induk selesai bila grup
   kosong; bila anggota yatim masih hidup, goroutine pemantau memeriksa tiap 500 ms sampai grup kosong.
   Celah mengirim sinyal ke grup asing DIPERKECIL, bukan ditiadakan: antara grup kosong dan pgid
   dinolkan masih ada jeda (paling lama 500 ms bila ada anggota yatim), dan PID harus berputar penuh dalam
   jeda itu agar grup asing sempat terkena (diperjelas di putaran 5, butir 7).
3. **Scan tidak basi.** `discover.Scan` hanya mengembalikan hasil pemindaian yang DIMULAI setelah
   panggilan: bila ada pemindaian berjalan, pemanggil ikut pemindaian berikutnya (dibagi dengan pemanggil
   lain yang datang sebelum ia mulai). Restart tidak lagi mendapat `ErrPortInUse` palsu.
4. **Menunggu pipa log hanya sekali.** Saat project exited, runner menunggu sisa log paling lama 1 detik
   SEKALI; poll berikutnya tidak menunggu lagi (proses yang lepas grup lewat `setsid` tapi masih memegang
   stdout tidak memperlambat status). Diubah di putaran 3, butir 6: ujung baca pipa TIDAK lagi ditutup di
   sini (menutupnya membuat proses lepas itu bisa berhenti kena SIGPIPE/EPIPE; tidak dijamin, lihat
   putaran 5, butir 7).
5. **Shutdown tidak bisa disusul Start.** `StopAll` menandai runner `closed` di bawah kunci Start;
   Start/Restart sesudahnya mengembalikan `ErrClosed` (HTTP 503).
6. **Body besar tanpa akses tidak menyentuh disk.** Diuji di nginx 1.28: tanpa penjaga, POST besar tanpa
   cookie ditulis penuh ke file sementara sebelum 401 (`client_max_body_size` kecil di `@exchange` dan
   `proxy_pass_request_body off` tidak mencegahnya). Perbaikan: `@exchange` membalas `401` polos untuk
   method selain GET/HEAD lewat `return` (fase rewrite, sebelum body dibaca; GET/HEAD dengan body ditutup
   di putaran 3, butir 1); `limit_conn` 200 per IP di
   blok host dev. Diuji di `scripts/e2e-nginx.sh` lewat `/proc/<worker>/fd` (dengan kontrol positif).
7. **Cookie `__Host-gate_s` ganda.** Komentar nginx dibetulkan (revisi putaran 10 dan 12: browser menolak
   `__Host-` ber-`Domain` induk, jadi ini lapis tambahan untuk klien non-browser). Go
   menolak (401) di `/_auth` dan `/exchange` bila header Cookie mentah memuat lebih dari satu cookie
   bernama access cookie. Nama cookie semula TIDAK diganti; diganti ke `__Host-gate_s` di putaran 9 (butir 4).
8. **Parameter `t` milik app diteruskan.** `t` dianggap token Gate hanya bila berbentuk token (43 karakter
   base64url) DAN hash-nya ada di tabel `links` (apa pun statusnya: aktif, dicabut, kedaluwarsa,
   terpakai). Selain itu diteruskan apa adanya ke app (tanpa dipaksa ke `@exchange` dan tanpa redirect).
   Bila ada beberapa `t`, yang dipilih untuk ditukar adalah `t` pertama yang token Gate; semua `t` dibuang
   dari URL tujuan redirect. (Putaran 13: nama dan nilai di-percent-decode dulu, jadi `%74=` dan nilai ber-escape
   juga dikenali; bentuk yang tetap tidak dikenali dicatat di "Putaran perbaikan 14".)
9. **Langkah TOTP tersimpan yang tidak masuk akal diabaikan.** Saat dimuat dari store, nilai lebih dari
   langkah sekarang + 1 diabaikan (dianggap -1, `slog.Warn`) supaya lompatan jam VPS tidak mengunci
   pemilik. Catatan pemulihan ada di `docs/INSTALL.md`.
10. **Validasi config lebih ketat.** `config.Load` menolak data sisa setelah objek JSON; `totp_secret`
    minimal 10 byte (80 bit; 16 karakter base32); hash PHC dibaca ketat (tanpa sisa karakter, salt >= 8
    byte, hash >= 16 byte); `owner_cookie`/`access_cookie` harus token RFC 6265; `domain`/`gate_host`
    harus hostname murni (tanpa skema, slash, port).
11. **E2E wajib di CI.** Guard `E2E_STRICT` dihapus; job `e2e` di CI memasang nginx + python3 dan
    menjalankan skrip.
12. **CSRF lintas situs ditolak.** Semua rute `owner()` (semua method) membalas 403 bila header
    `Sec-Fetch-Site` ada dan bukan `same-origin`/`none`. Klien tanpa header tetap lolos.
13. **Catch-all `default_server` wajib** (443 dan 80, IPv4 dan IPv6 berpasangan) dan site default bawaan
    Debian/Ubuntu dihapus (bagian tersendiri di `docs/INSTALL.md`). Blok gate memakai format log tanpa
    query dan `error_log` `crit`. Akibatnya host `0-dev` (tak cocok regex) ditutup koneksinya (444), bukan
    404 dari Gate; `99999-dev` tetap cocok regex dan dijawab 401 oleh Gate.
14. **Slot argon2 terpisah.** `CheckPassword` (pemilik yang sudah login) punya slot sendiri (1), terpisah
    dari slot Login publik (2), supaya banjir login tidak memblokir pemilik.
15. **Dokumen** disesuaikan (bagian ini, bagian nginx di atas, `docs/INSTALL.md`, `docs/e2e-checklist.md`).

#### Putaran perbaikan 3 (2026-12-19; temuan review yang sudah diverifikasi dua reviewer; dikerjakan implementer, bukan keputusan baru pemilik)

1. **GET/HEAD dengan body tanpa akses tidak menyentuh disk.** Penjaga method di `@exchange` tidak menutup
   GET yang membawa body. Perbaikan di `deploy/nginx.conf.example`: `map "$http_content_length$http_transfer_encoding"
   $devgate_has_body` (kosong atau `0` = tanpa body, selain itu = ada body) di level `http`; `@exchange`
   memakai `if ($devgate_has_body) { ...; return 401 "unauthorized"; }` di samping penjaga method (header
   `add_header` sama persis) dan `client_max_body_size 1`. Penukaran token GET biasa tetap `302`; upload sah
   dengan cookie lewat `location /` dan tidak terpengaruh. **Batasan diketahui:** HTTP/2 yang membawa body
   tanpa `Content-Length` tidak terlihat oleh map; body itu jatuh ke `client_max_body_size 1` dan dijawab
   `413` (bukan `401` polos), tetapi tetap tidak ditulis ke disk. Diuji di `scripts/e2e-nginx.sh` (tes (f):
   GET+`Content-Length` dan GET+chunked, 401 polos, tanpa file sementara).
2. **Beberapa port listen per project.** Tabel `project_listen_ports` (satu port) diganti
   `project_listen_history` (kunci project+port, maksimum 8 terbaru per project, `store.MaxListenPorts`);
   `Runner.PortsOf` mengembalikan port tetap lalu semua port listen (terbaru dulu, tanpa duplikat). Runner
   mencatat semua listener loopback sah milik grup, bukan hanya yang pertama. Galat DB saat membaca/mencatat
   dicatat lewat `slog.Warn` (pencatatan yang gagal diulang pada poll berikutnya). Migrasi DB lama otomatis
   di `store.Open`.
3. **Nama cookie dengan spasi.** `__Host-gate_s =nilai` dibaca `net/http` sebagai `__Host-gate_s`, tetapi lolos penghitung
   duplikat dan map nginx. Go kini men-trim spasi/tab di nama (`strings.Trim(name, " \t")`, bukan `TrimSpace`; putaran 10) setelah memisah di `=`; map nginx memakai pola
   `\s*__Host-gate_s\s*=` (tiga baris; awalan `\s*` ditambah di putaran 4, butir 5). Diuji di unit test dan
   `scripts/e2e-nginx.sh` (kasus map).
4. **Pemeriksaan token dibatasi.** Paling banyak 4 parameter `t` berbentuk token (`maxTokenChecks`) yang
   diperiksa ke DB per request; lebih dari itu ditolak 401 polos (fail-closed, putaran 9 butir 3; semula "selebihnya diabaikan"), supaya
   satu URL berisi ratusan `t=` tidak memicu ratusan query dan token Gate di urutan belakang tidak terbawa ke app dev. Semua `t` tetap dibuang dari URL redirect.
5. **Galat DB pada `KnownToken` tidak meloloskan request.** `links.Service.KnownToken` dan antarmuka
   `accessService` kini mengembalikan `(bool, error)`. Galat membuat `/_auth` dan `/exchange` menjawab `401`
   polos (dicatat `slog.Warn`), bukan menganggap `t` sebagai parameter app. Komentar lama ("galat dianggap
   tidak dikenal") dibetulkan.
6. **Pipa log tidak lagi membunuh proses lepas.** `finishLog` hanya menunggu sisa log sekali dan TIDAK
   menutup ujung baca pipa. Goroutine penguras di `Start` terus menguras ke ring log sampai semua penulis
   menutup pipa (EOF); ia dihentikan lewat `closeLog` saat `Stop` dan saat `Start` ulang project yang sama
   (ujung baca lama dilepas), sehingga tidak bocor. Proses yang lepas grup (`setsid`) dan masih memegang
   stdout kini bertahan selama project belum di-Stop/Start ulang; `Stop` melepas pipa sehingga proses itu
   BISA berhenti kena SIGPIPE/EPIPE pada tulisan berikutnya (disengaja: project memang dihentikan). Ini
   tidak dijamin: tergantung runtime proses itu (Python atau `trap` PIPE bisa tetap hidup); hentikan manual.

#### Putaran perbaikan 4 (2026-12-19; temuan review putaran 3 yang sudah diverifikasi dua reviewer; dikerjakan implementer, bukan keputusan baru pemilik)

1. **Port kedua tidak lagi terlewat.** Pencatatan port listen kini berjalan atas SEMUA listener sah milik
   grup SEBELUM pemilihan state; sebelumnya `case ownPort` (app listen di port tetap) melewati pencatatan,
   sehingga port kedua (mis. tetap 3000 + 4000) tidak tercatat. State tetap `running` di port tetap.
2. **Port yang masih listen tidak tergeser dari riwayat.** Pencatatan sekali per proses membuat "seen" port
   lama tak pernah diperbarui, sehingga port yang masih hidup bisa terbuang saat ada lebih dari 8 port.
   `noteListen` kini mencatat ulang tiap `listenRefresh` (5 menit) selama port itu masih listen (bukan tiap
   poll). **Tidak dikerjakan:** melindungi port yang masih punya link aktif dari pembuangan; `links.project`
   menyimpan path penuh, bukan nama folder, sehingga pencocokan ke riwayat per-nama-folder tidak murah.
3. **Tombol Stop pada `exited`.** UI mengaktifkan Stop juga untuk status `exited`. Server idempoten
   (`Stop` pada project tanpa grup hidup hanya melepas pipa log dan menghapus entri; tes). Stop membunuh
   ANGGOTA GRUP proses; proses yang lepas grup (`setsid`) bukan anggota: ia mati hanya bila MASIH MENULIS
   ke stdout DAN runtime-nya mati kena SIGPIPE/EPIPE (tidak dijamin; Python atau `trap` PIPE bisa tetap
   hidup, hentikan manual). `docs/e2e-checklist.md` dikoreksi.
4. **FD pipa log tidak tertahan.** Goroutine penguras menutup ujung baca saat EOF (semua penulis selesai),
   tidak menunggu Stop; FD tidak naik per project exited (tes). Proses lepas yang masih menulis tidak
   terpengaruh karena EOF baru terjadi setelah semua penulis menutup pipa.
5. **Map cookie nginx.** Pola kini `^\s*__Host-gate_s\s*=` (dan padanannya di pola tengah/akhir lewat `;\s*`),
   sehingga `Cookie:<TAB>__Host-gate_s=S; a=1` tidak lolos ke app dev. E2E menambah kasus tab di depan dan tab
   sebelum `=`. **GET HTTP/2 tanpa Content-Length** kini diuji murah di e2e lewat h2c (`http2 on` di port uji,
   `curl --http2-prior-knowledge -T -`): tidak ada file sementara (jaring `client_max_body_size 1`); batasan
   butir 1 putaran 3 tetap berlaku untuk kode status (413, bukan 401 polos).
6. **Sinkron komentar/dokumen** yang menyebut satu "port listen terakhir" atau "tutup pipa" (runner, web,
   UI, checklist, spek) menjadi "beberapa port listen sah terakhir" dan "pipa ditutup saat EOF atau saat
   Stop/Start ulang".

#### Putaran perbaikan 5 (2026-12-19; temuan review putaran 4 yang sudah diverifikasi dua reviewer; dikerjakan implementer, bukan keputusan baru pemilik)

1. **Riwayat port tidak tergeser (A).** Begitu satu poll menemukan port yang jatuh tempo (baru terlihat, atau
   sudah 5 menit sejak dicatat), SEMUA port sah yang masih listen pada poll itu dicatat ulang, tidak menunggu
   5 menit per port; port yang sedang ditampilkan (`valid[0]`) dicatat paling akhir sehingga menjadi yang
   terbaru, bukan yang tertua. Dengan 9 port sah sekaligus (riwayat maksimum 8), port tampil dan port tetap
   tetap ada di `PortsOf`; port utama yang terus listen tidak tergeser oleh port lain yang datang-pergi dalam
   kurang dari 5 menit. Tes: `TestNineListenersKeepShownAndFixedPort`, `TestMainPortSurvivesChurnOfOtherPorts`.
2. **Log lama tidak tercampur log baru (B).** `Start` kini melepas penguras proses lama (`closeLog`, yang
   sekarang juga menunggu penguras selesai dan mem-flush sisa baris tanpa newline) SEBELUM penguras baru
   jalan. Sebelumnya sisa baris lama ("partial") menyatu dengan keluaran baru ("partialnew"). Tes:
   `TestRestartDoesNotMixPartialLineWithNewOutput`.
3. **Gagal menulis DB menunda percobaan ulang (C).** Galat `AddListenPort` menjadwalkan percobaan ulang 30
   detik untuk port yang gagal dan membatalkan sisa batch, supaya DB yang macet tidak menambah waktu tunggu
   (maks 3 detik) pada tiap poll. Tes: `TestListenWriteFailureBacksOff` (jam palsu).
4. ~~**Tidak ada baris "manual" ganda (D).**~~ **DICABUT di putaran 6** (lihat "Putaran perbaikan 6", butir 1):
   menandai semua `Status.Listen` sebagai milik folder membuat port kedua project yang running hilang dari UI.
5. **Cabut semua akses melanjutkan semua port (E).** UI memakai `Promise.allSettled`: semua port dicoba
   walau ada yang gagal, lalu pesan menyebut port yang gagal (beserta alasannya) dan yang berhasil.
6. **E2E h2 lebih ketat (F).** Tes GET HTTP/2 tanpa Content-Length menunggu curl benar-benar selesai,
   mewajibkan status 413 atau 401, memakai PID curl yang sebenarnya (bukan subshell), dan memasukkannya ke
   daftar `PIDS` yang dibunuh trap cleanup bila tes gagal.
7. **Klaim dokumen diperjelas (G).** (a) "Proses lepas pasti mati kena SIGPIPE" diganti: ia BISA berhenti
   kena SIGPIPE/EPIPE saat pipa dilepas, tergantung runtime proses itu (Python atau `trap` PIPE bisa tetap
   hidup); tidak dijamin, hentikan manual. (b) "Tidak pernah menyinyal grup asing" diganti: celahnya
   DIPERKECIL (PID harus berputar penuh dalam jeda paling lama 500 ms antara grup kosong dan pgid dinolkan);
   komentar `runner.go` disesuaikan. (c) Referensi putaran dan komentar tes yang menyebut satu "port listen
   terakhir" dibetulkan. (d) `docs/INSTALL.md` langkah 7: `grep -rn default_server /etc/nginx/` sebelum
   memasang catch-all, dan dampak ke site lain (`duplicate default server`; perilaku "server pertama jadi
   default" berubah menjadi penolakan).

#### Putaran perbaikan 6 (2026-12-19; temuan review putaran 5 yang sudah diverifikasi; dikerjakan implementer, bukan keputusan baru pemilik)

1. **Butir D putaran 5 dibatalkan (I1).** `/api/folders` kembali menandai hanya `Status.Port` sebagai milik
   folder (seperti sebelum putaran 5), dan field `runner.Status.Listen` dihapus (tidak ada pemakai lain:
   pencatatan riwayat memakai daftar lokal di `statusOf`). Alasan: dengan semua listener grup ditandai milik
   folder, port kedua project yang running tidak punya baris mana pun, sehingga tidak bisa dibuka, dibagikan,
   atau dicabut dari UI. Sekarang port kedua tampil sebagai baris "manual" (nama dari folder kerja proses
   lewat `discover.DisplayName`, bukan nama project di daftar folder; `ports=[port]`)
   yang bisa Buka/Bagikan/Cabut; harganya: baris tampil terpisah dari baris project. Tes:
   `TestSecondPortOfRunningProjectShownAsOpenableRow` (menggantikan `TestExternalRowsHideAllGroupListeners`).
2. **Port yang tergeser lalu kembali dicatat ulang segera (M1).** Tiap poll `noteListens` membuang entri
   `noted` untuk port yang tidak listen pada poll itu (juga saat tidak ada yang listen). Tes:
   `TestDisplacedPortRecordedAgainWhenItReturns`.
3. **Penguras lama dilepas sebelum proses baru lahir (M2).** `Start` memanggil `closeLog` proses lama
   SEBELUM `cmd.Start()` (proses lama pasti sudah selesai di titik itu). Jeda menunggu penguras (sampai ~1,2
   detik bila ada penulis lepas) tidak lagi berlangsung saat proses baru sudah hidup tetapi belum terdaftar,
   jadi tidak ada proses tak terlacak bila Stop datang di tengah jeda itu. `startMu` tetap dipegang selama
   jeda (tidak dikurangi). Tes: `TestRestartSpawnsNewProcessAfterOldLogReleased`.
4. **Stop menutup penguras sebelum menghapus entri (M3).** `Stop` memanggil `closeLog` SEBELUM
   `delete(r.procs, ...)`, sehingga `Start` yang datang segera sesudahnya masih melihat proc lama dan ikut
   menunggu penguranya; log tidak tercampur. Tes: `TestStartRightAfterStopDoesNotMixLog`.
5. **Pesan cabut-akses tidak tertimpa (M4).** `revokeAll` memanggil `refresh()` dulu, baru menulis pesan
   (gagal per port, atau "Akses ke port ... dicabut").
6. **E2E h2 jujur (M5).** Batas tunggu curl h2 diturunkan ke ~3 detik (penolakan dini selesai seketika);
   pemeriksaan status 413/401 dan file sementara tetap.
7. **INSTALL langkah 7 (M6).** Pemeriksaan `default_server` memakai
   `sudo nginx -T 2>/dev/null | grep -E '^# configuration file|default_server'` (diganti di putaran 7, butir 5;
   mencakup berkas `include`
   di luar `sites-enabled`).

#### Putaran perbaikan 7 (2026-12-19; temuan review putaran 6 yang sudah diverifikasi; dikerjakan implementer, bukan keputusan baru pemilik)

1. **Jeda coba-ulang DB tidak terhapus prune.** Pembuangan entri `noted` (putaran 6, butir 2) ikut menghapus
   jeda 30 detik setelah gagal tulis, sehingga port yang keluar-masuk memicu tulis tiap poll. Jeda kini
   disimpan terpisah (`proc.retryUntil`, satu per proses, tidak di-prune; dihapus saat tulis berhasil) dan
   berlaku untuk seluruh batch. Tes: `TestListenRetryNotResetByPortFlapping` (maksimum 1 percobaan per 30 detik).
2. **Start yang pasti gagal tidak memutus log lama.** Sebelumnya `closeLog` proses lama (putaran 6) jalan
   sebelum `cmd.Start()`, sehingga Start gagal (binary tak ada, folder hilang) tetap memutus penulis lepas lama.
   Kini `Start` membangun `cmd` dan memeriksa dulu `cmd.Err`, path berslash (`exec.LookPath`; relatif dihitung
   dari folder project), dan `os.Stat(dir)`, baru `closeLog`, lalu `cmd.Start()`. Urutan closeLog-sebelum-Start
   tetap. Kegagalan `cmd.Start()` yang tak terduga (mis. izin) masih bisa memutus pipa lama. Tes:
   `TestFailedStartKeepsDetachedWriterAlive`.
3. **Pesan "Cabut semua akses" tahan timpa.** `refresh()` kini mengembalikan promise yang sedang berjalan.
   `revokeAll` menulis pesan segera, lalu menunggu refresh yang berjalan, refresh sekali lagi, dan menulis
   ulang pesannya, sehingga galat poll tidak menimpanya. (Kalimat lama "GET yang menggantung tidak
   menahannya" tidak tepat: lihat putaran 8, butir 1.)
4. **Tes M2 tidak flaky.** `TestRestartSpawnsNewProcessAfterOldLogReleased` menunggu isi marker (ditulis
   atomik) dan membandingkan URUTAN: begitu PID proses baru terlihat, `logDone` proses lama harus sudah tertutup
   (tanpa `sleep` tipis). Dijalankan `-count=20`.
5. **INSTALL langkah 7.** Pemeriksaan `default_server` memakai
   `sudo nginx -T 2>&1 | grep -E '^# configuration file|default_server|\[emerg\]'` (galat konfigurasi tampil),
   dengan `sudo grep -rn default_server /etc/nginx/` sebagai cadangan bila `nginx -t`/`-T` gagal.
6. **Dokumen.** Baris tambahan untuk port kedua project running ditulis di "Daftar di UI"; aturan pencatatan
   riwayat (prune, jeda) di "Model data"; nama baris kedua dikoreksi (folder kerja proses lewat
   `discover.DisplayName`, bukan nama project) di spek (putaran 6 butir 1) dan `docs/e2e-checklist.md`.

#### Putaran perbaikan 8 (2026-12-19; temuan review putaran 7 yang sudah diverifikasi; dikerjakan implementer, bukan keputusan baru pemilik)

1. **Batas waktu request UI (M1).** Bila GET poll menggantung, refresh kedua mendapat promise yang sama sehingga
   pesan "Cabut semua akses" bisa tertimpa. `api()` kini memakai `AbortSignal.timeout(8 detik)`
   (`API_TIMEOUT_MS`; DIREVISI putaran 13: batas ini hanya untuk GET dan endpoint cepat, Stop 15 dtk dan Restart 30 dtk;
   galat yang tampil menyebut batas yang dipakai, mis. "server tidak menjawab (batas waktu 8 detik)"), jadi promise lama pasti
   selesai dan refresh berikutnya benar-benar baru. `REFRESH_WAIT_MS` = `API_TIMEOUT_MS` + 2 detik (lebih besar
   dari batas request, supaya promise yang ditunggu pasti sudah selesai). Kalimat putaran 7 butir 3
   dikoreksi: menunggu refresh dibatasi, dan batas itu bergantung pada batas waktu request ini.
2. **Satu refresh pada kasus biasa (M2, M7).** Fungsi bersama `refreshFresh()`: bila ada refresh berjalan, tunggu
   dia (dengan batas) lalu refresh baru; bila tidak ada, cukup satu refresh baru. Dipakai `revokeAll`, Cabut
   link, daftar perintah custom, aksi folder (Jalankan/Stop/Restart), dan pembuatan link bagikan.
3. **Pesan aksi baru tidak ditimpa (M3).** Penghitung `actionSeq` naik tiap aksi pemilik memulai
   (`startAction()` yang juga menghapus pesan lama). `revokeAll` menyimpan nilainya dan hanya menulis ulang
   pesannya bila belum ada aksi lain yang dimulai selama menunggu.
4. **Galat folder dibungkus (M4).** `Start` menyertakan galat `os.Stat(dir)` asli (`%w`, mis. izin ditolak vs tak
   ada) ke error yang dicatat `slog.Error` di pemanggil; klien tetap hanya menerima pesan umum. Folder yang
   bukan direktori punya pesan sendiri ("bukan folder").
5. **Jeda DB dipasang sebelum menulis (M5).** `retryUntil` diisi di bawah kunci yang sama dengan pemeriksaan,
   SEBELUM `AddListenPort`; hanya batch yang sukses seluruhnya menghapusnya. Poll bersamaan (mis. `Status` dan
   `StatusAllWith` dari dua request; saat itu masih `StatusAll`) tidak ikut mencoba. Tes: `TestConcurrentPollsDuringDBFailureWriteOnce`.
6. **Tes Start gagal diperluas (M6).** `TestFailedStartKeepsDetachedWriterAlive` kini mencakup path absolut tak
   ada, nama tanpa slash tak ada di PATH, path relatif berslash tak ada, folder hilang, dan folder yang berupa
   berkas; penulis lepas lama tetap hidup di semua kasus. `TestStartRelativeSlashBinaryInProjectDirWorks`
   memastikan `bin/x` executable di folder project (pola `bin/rails server`) tetap jalan.

**Status butir terbuka putaran 5 (diperbarui 2026-12-19, ditutup di putaran 9 dan 12):** (a) batas `t`
(`maxTokenChecks`) sudah fail-closed (putaran 9, butir 3). (b) "Cabut semua akses" pada project `running`
hanya mencabut port yang sedang dipakainya (riwayat tidak disentuh, sengaja: riwayat hanya relevan saat
project mati). (c) Filter cabut-akses lintas project: DIKERJAKAN di putaran 12 (K1), lihat di bawah.

### Putaran perbaikan 9 (2026-12-19, empat keputusan pemilik produk)

Semua butir di bawah **disetujui pemilik produk pada 2026-12-19** dan menggantikan butir spek yang
bertentangan (butir-butir itu sudah diubah di tempatnya, bukan hanya diberi catatan).

1. **Port tetap yang tak sah diganti walau sedang dipakai.** `Runner.portFor` memeriksa `allowed(port lama)`
   LEBIH DULU. Port lama di blocklist/di luar rentang tak pernah dipakai lagi: diganti port baru (`slog.Warn`)
   walau sedang dipakai proses lain. Port lama yang sah dan sedang dipakai tetap `ErrPortInUse` (spek "Port tetap
   per project"). Alasan: port tak sah tak boleh dipakai ulang demi kestabilan link, dan galat "port dipakai"
   untuk port yang memang sudah dilarang membingungkan. Tes: `TestStickyPortNotAllowedButInUseIsReplaced`
   (menggantikan `...StaysErrPortInUse`) dan `TestStickyPortAllowedButInUseStaysErrPortInUse`.
2. **Batas 20 sesi per link, dengan pemakaian ulang sesi.** Batas tetap 20 (tertua dibuang). `/exchange` yang
   membawa tepat satu cookie akses sah untuk link yang sama (id link token = id link sesi) dan port yang sama
   tidak membuat sesi baru: 302 bersih tanpa `Set-Cookie`, tanpa perpanjangan (umur tak melewati `expires_at`
   link). Lewat `links.Service.ExchangeWithSession` (`Exchange` memanggilnya dengan cookie kosong). Token owner
   tetap sekali pakai. Alasan: buka-ulang link bagikan tidak boleh menghabiskan jatah 20 sesi dan membuang sesi
   perangkat lain. Tes: `TestExchangeReusesSessionOfSameLink`, `TestExchangeReusesValidSessionNoNewCookie`.
3. **Parameter `t` berbentuk token: fail-closed.** Bila jumlah `t` berbentuk token (43 karakter base64url)
   lebih dari `maxTokenChecks` (4), `/_auth` dan `/exchange` menjawab 401 polos tanpa query DB dan tanpa
   meneruskan ke app dev, walau cookie sah dan walau salah satunya token Gate sah. `t` yang tak berbentuk
   token tidak dihitung. Putaran 3 butir 4 ("selebihnya diabaikan") sudah diubah. Alasan: token Gate yang
   terselip di urutan belakang tidak boleh terbawa ke app. Tes: `TestTooManyTokenShapedParamsDenied`.
4. **Cookie akses bawaan jadi `__Host-gate_s`.** Default `access_cookie` di config, `config.example.json`,
   map nginx (tiga pola; `-` di luar kelas karakter adalah literal, tak perlu escape), `scripts/e2e-nginx.sh`,
   INSTALL, checklist, dan tes ikut berganti. Awalan `__Host-` membuat browser mewajibkan `Secure`, `Path=/`, dan
   TANPA `Domain`; `devhost.go` sudah memasang ketiganya (tes memeriksa `Set-Cookie`), sehingga situs saudara
   tak bisa menanam cookie bernama sama dari subdomain lain. Validasi nama tetap token RFC 6265 (`__Host-`
   sah). `owner_cookie` (`gate_owner`) TIDAK diubah. Catatan: `__Host-` hanya tersimpan lewat HTTPS
   (Cloudflare sudah HTTPS; e2e memakai header manual). Soal instalasi lama, lihat "Putaran perbaikan 10"
   butir 1 (revisi: cookie lama TIDAK otomatis tak berlaku; sesi lama harus dicabut lewat langkah upgrade).

**Butir terbuka putaran 9 ditutup di putaran 12:** filter cabut-akses lintas project (K1) dan websocket
setelah pencabutan (K2).

### Putaran perbaikan 10 (2026-12-19, temuan review putaran 9)

1. **Upgrade dari `gate_s`: semua akses lama dicabut (keputusan pemilik produk 2026-12-19, disetujui pemilik).**
   Alasan: tanpa map transisi, instalasi yang masih memakai `access_cookie` `"gate_s"` (config.example.json
   lama menulisnya eksplisit) tetap menerbitkan `gate_s`, sedangkan map nginx baru hanya membuang
   `__Host-gate_s`, sehingga cookie akses bocor ke app dev. Klaim putaran 9 "cookie lama otomatis tak
   berlaku" dan "`access_cookie` eksplisit tidak terpengaruh" DIBETULKAN: yang benar, cookie lama hanya tak
   berlaku bila sesi lama dicabut, dan config eksplisit `gate_s` justru terpengaruh (bocor). Langkah upgrade
   eksplisit dan berurutan ada di `docs/INSTALL.md` ("Upgrade dari cookie `gate_s`"): (a) hapus
   `access_cookie` dari config (atau isi `__Host-gate_s`); (b) pasang map baru; (c) hentikan devgate, jalankan
   `gate revoke-all -config ...`, reload nginx (map baru aktif), baru start devgate (urutan diperbaiki di putaran 17, Q1:
   reload SEBELUM start, supaya tak ada jeda tempat Gate menerbitkan `__Host-gate_s` ke nginx yang masih memakai map lama). `config.example.json` tidak
   lagi menulis `access_cookie`. Pilihan mekanisme: subcommand `gate revoke-all` (menandai semua link
   dicabut, sehingga sesi turunannya tak berlaku; `Store.RevokeAllLinks`), bukan perintah `sqlite3` mentah,
   karena tak butuh CLI sqlite dan memakai jalur pencabutan yang sama dengan UI. Tes:
   `TestRevokeAllRevokesLinksAndSessions`, `TestRevokeAllLinks` (store).
2. **Peringatan startup untuk nama lama.** `config.Load` menulis `slog.Warn` bila `access_cookie` = `"gate_s"`
   (tetap diterima agar instalasi tidak putus). Tes: `TestLoadWarnsOnLegacyAccessCookieName`.
3. **Duplikat cookie: trim hanya spasi/tab.** `dupAccessCookie` memakai `strings.Trim(name, " \t")`
   (bukan `TrimSpace`; spek putaran 2 butir 3 sudah disesuaikan), karena spasi Unicode (U+2000, U+00A0, U+0085) tidak dibuang `net/http` dan tidak boleh
   membuat nama beda dianggap cookie akses. Tes: `TestDuplicateAccessCookieUnicodeSpaceNotDuplicate`.
4. **Penjelasan cookie ganda diperbaiki.** Dengan `__Host-` browser menolak cookie ber-Domain induk, jadi
   dua cookie akses hanya bisa datang dari klien non-browser (curl) atau nama tanpa awalan itu; penolakan
   ganda di Go adalah lapis tambahan. Komentar `devhost.go` dan `nginx.conf.example` serta checklist (uji lewat
   curl) disesuaikan; kontradiksi dengan komentar "situs saudara tak bisa menanam cookie itu" dihilangkan.
5. **Dokumen kecil.** Komentar `portFor`: `ErrPortInUse` hanya untuk port SAH yang sedang dipakai. Checklist:
   contoh nama mirip `x__Host-gate_s` dan `__Host-gate_s_x`. Rencana menyebut `ExchangeWithSession`.

### Putaran perbaikan 11 (2026-12-19, temuan sisa review putaran 9)

Hanya uji; kode Go tidak berubah. `scripts/e2e-nginx.sh` kini memeriksa lewat nginx sungguhan:
1. **Atribut cookie akses:** `Set-Cookie` penukaran memuat `__Host-gate_s`, `Secure`, `Path=/` dan tidak
   memuat `Domain` (syarat awalan `__Host-`).
2. **Fail-closed `t`:** 5 token palsu + 1 asli -> 401 (tanpa cookie dan dengan cookie sah); 5 token palsu
   dengan cookie sah -> 401; 4 parameter `t` (satu asli) -> penukaran normal, semua `t` dibuang dari `Location`.
3. **Pakai ulang sesi:** penukaran link bagikan kedua kali dengan cookie sah milik link yang sama -> 302 bersih
   tanpa `Set-Cookie`, cookie pertama tetap sah; tanpa cookie -> terbit cookie baru yang berbeda.
Ketiganya diuji dengan mutasi (batas `t` diubah, reuse dimatikan, `Secure` dimatikan): e2e gagal pada
pemeriksaan yang bersangkutan.

### Putaran perbaikan 12 (2026-12-19, dua keputusan pemilik produk dan temuan review akhir)

**K1 (DIGANTI di putaran 18, R2).** Putaran 12 memutuskan baris project berhenti melewati port riwayat yang kini dipakai proses
lain dan melaporkannya di `skippedPorts`. Aturan itu DIHAPUS pada 2026-12-19 (lihat "Putaran perbaikan 18"): sesudah pencabutan
menjadi per port DAN project (K4) tak ada lagi yang perlu dilewati. Butir "Cabut semua akses tepat sasaran" (putaran 2
butir 1) mengikuti aturan terbaru.

**K2 (disetujui pemilik produk 2026-12-19): websocket setelah pencabutan = batasan yang didokumentasikan.**
Koneksi yang sudah terbuka hidup sampai ditutup klien (auth hanya di request upgrade); sambungan baru ditolak.
Alasan: memutus koneksi terbuka butuh proxy sendiri atau reload nginx, di luar pendekatan A. Pertanyaan terbuka
ditutup di "Aturan akses", INSTALL (bagian 11), dan checklist (bagian 9).

Temuan review akhir (semua sesuai spek):
- **O1** `gate revoke-all` menolak bila berkas database belum ada (tidak membuat database kosong), mencetak path
  ABSOLUT dan jumlah link dicabut serta sesi aktif yang terdampak (`Store.ActiveSessions`). Bawaan `db_path` di
  INSTALL diluruskan: bawaan kode `gate.db` relatif terhadap direktori kerja, jadi config harus mengisi
  `/var/lib/devgate/gate.db` (sudah ada di `config.example.json`). Tes: `TestRevokeAllMissingDBFailsWithoutCreating`,
  `TestRevokeAllPrintsAbsolutePath`.
- **O2** Langkah upgrade INSTALL menambah build + install binary baru SEBELUM `revoke-all`, disambung `&&` supaya
  Gate tidak start bila pencabutan gagal.
- **O3** `api()` tidak lagi menelan `TimeoutError` saat membaca body (galat "server tidak menjawab (batas waktu 8
  detik)"); hanya body kosong yang ditelan. `doRefresh` menolak respons non-array; dialog Bagikan menolak respons
  tanpa `url`. Tes: `TestUIApiBodyTimeoutIsError`.
- **O4** Tombol buat link bagikan memanggil `startAction()` di awal.
- **O5** Spek: penjelasan cookie ganda dan `TrimSpace` diluruskan (putaran 2, 3, 6) sesuai putaran 10.
- **O6** Komentar `serve` dan `revokeAllCmd` dipisah di `cmd/gate/main.go`.

### Putaran perbaikan 13 (2026-12-19, temuan review akhir putaran 5-11; semua sesuai spek)

- **G1 Batas waktu per endpoint.** `api()` menerima `timeoutMs` opsional. GET dan endpoint cepat tetap 8 dtk
  (`API_TIMEOUT_MS`); Stop 15 dtk (`STOP_TIMEOUT_MS`) dan Restart 30 dtk (`RESTART_TIMEOUT_MS`) karena server sah
  memakai sampai ~11 dtk (SIGTERM 5 + SIGKILL 3 + 1 + tunggu log 1 + margin 1; semula tertulis ~9 dtk, dikoreksi di putaran 14 dan 16) dan ~21 dtk (Stop + batas Start 10; semula ~19 dtk). Konstanta server
  diekspor sebagai `runner.MaxStopDuration` dan `runner.MaxRestartDuration`; tes membandingkan `app.js` dengan
  keduanya. `REFRESH_WAIT_MS` tetap diturunkan dari `API_TIMEOUT_MS` (refresh hanya berisi GET). Pesan galat
  menyebut batas yang dipakai. Tes: `TestUITimeoutsExceedServerLimits`, `TestUIApiBodyTimeoutIsError`.
- **G2 Satu snapshot listener per request.** `/api/folders` memindai SEKALI; hasilnya dipakai untuk baris manual dan
  status lewat `Runner.StatusAllWith(listeners, scanErr)`
  (`StatusAll` lama dihapus di putaran 14; tesnya dipindah). Satu snapshot membuat respons KONSISTEN antar bagiannya
  (status dan baris manual tidak saling bertentangan); ia TIDAK mencegah proses yang baru listen
  sesudah pindai (lihat batasan di putaran 14, M1). Tes: `TestFoldersUsesSingleListenerSnapshot`, `TestStatusAllWithDoesNotScan`.
- **G3 `refreshFresh` tidak menunggu promise basi.** Setelah batas tunggu, refresh yang menggantung dilepas
  (`refreshing = null`) sehingga refresh berikutnya benar-benar baru; `finally` refresh lama tidak menghapus refresh
  yang lebih baru. Tes: `TestUIRefreshFreshReleasesStaleRefresh`.
- **G4 Parameter `t` disamarkan (keamanan).** Nama parameter dan nilainya di-percent-decode seperti parser app dev
  sebelum dicocokkan: `%74=<token>` dan `t=<token ber-escape>` kini dikenali sebagai token Gate (dihitung, dicek,
  ditukar, dan dibuang dari `rest`/redirect), sehingga tak bisa lolos ke app dev dengan cookie sah. Escape rusak
  dibaca apa adanya (tak mungkin berbentuk token). Tes: `TestEncodedTokenParamsCannotSmuggleToApp`,
  `TestSplitTokenDecodesNameAndValue`, plus e2e (h). Bentuk yang tidak dicakup: lihat putaran 14.
- **G5 e2e lebih ketat.** `Path=/` harus persis (`; Path=/;` atau akhir baris, bukan `/sub`); pakai ulang sesi harus
  tanpa header `Set-Cookie` sama sekali; kasus baru `%74=<token>`, nilai ber-escape, dan token terpakai dengan
  cookie sah (semua dibersihkan 302, tidak diteruskan).

### Putaran perbaikan 14 (2026-12-19, temuan review putaran 13; semua sesuai spek)

- **M1 Koreksi klaim G2 dan batasan yang diketahui.** Satu snapshot hanya membuat respons konsisten; ia TIDAK
  mencegah port project yang baru listen sesudah pindai ikut dicabut (mis. A berhenti dengan riwayat 3002, B mulai
  listen di 3002 sesudah pindai -> A tetap `ports:[3002]`). **Batasan yang diketahui:** jendela ini pendek; dialog
  konfirmasi menyebut port yang akan dicabut; keputusan cabut memakai data yang bisa sudah lewat beberapa detik
  (interval poll 3 dtk + waktu pemilik membaca dialog). Dampaknya terbatas pada akses ke port yang memang baru
  dipakai project lain dan bisa dibuat ulang. Kalimat G2 di atas sudah dikoreksi.
- **M2 Nomor urut refresh.** `doRefresh` memberi nomor urut; hasil DAN galat refresh dengan nomor lama diabaikan bila
  sudah ada refresh yang lebih baru (refresh yang dilepas `refreshFresh` tak lagi bisa menimpa data baru). Fungsi
  `loadAll`/`applyRefresh`/`onRefreshError` dipisah dari DOM agar bisa diuji node.
- **M3 Tes refresh diperketat.** `TestUIRefreshFreshReleasesStaleRefresh` kini mewajibkan `refreshing === p3` (refresh
  #3 yang menggantung tetap menjadi refresh berjalan saat #1 yang basi selesai), hasil #1 tidak diterapkan, dan galat
  refresh lama diabaikan. Diverifikasi dengan tiga mutasi (hapus guard `refreshing === p`, hapus pemeriksaan nomor pada
  hasil, hapus pada galat): tes gagal pada tiap mutasi.
- **M4 Dokumen dan komentar.** Spek (catatan implementasi, putaran 2 butir 8, putaran 8 butir 1) disesuaikan;
  `Runner.StatusAll` dihapus karena hanya dipakai tes (tes dipindah ke `StatusAllWith`:
  `TestStatusAllWithUsesOneSnapshot`, `TestStatusAllWithExitedNeedsNoListeners`); komentar `folders.go` ("dipakai tiga
  kali") dibetulkan.
- **I1 `MaxStopDuration`/`MaxRestartDuration` adalah perkiraan, bukan jaminan.** Komentar dikoreksi: nilainya kini
  eskalasi (5+3+1 dtk) + `logSettle` (1 dtk) + margin 1 dtk = 11 dtk (Stop) dan 21 dtk (Restart); TIDAK termasuk
  waktu menunggu `startMu` bila Start/Stop project lain berjalan. Batas UI (15 dan 30 dtk) tidak berubah dan tetap di
  atas nilai ini (dijaga tes).
- **Bentuk `t` yang masih lolos ke app dev (sengaja TIDAK ditambah decoding):** `%2574` (encoding ganda), `+t` dan
  `%20t` (nama dengan spasi), `t[]` (notasi array), `a=1;t=<token>` (pemisah `;`), `t=<token>%` (escape rusak di
  ujung), byte NUL, dan huruf fullwidth. Alasan: bentuk-bentuk ini bergantung pada parser tiap framework; mengejarnya
  satu per satu tak pernah tuntas dan berisiko salah-tolak parameter sah. Pemegang cookie akses yang sah SUDAH
  memegang token (mereka menukarnya) dan bisa mengirimnya ke app lewat parameter apa pun; TANPA cookie sah tidak ada
  bentuk `t` yang memberi akses, karena `/_auth` menolak request tanpa cookie, dan token hanya berguna lewat
  `/exchange` yang membuang SEMUA bentuk `t` yang dikenali. Pengamanan utama tetap: token di URL hanya sekali tampil dan
  tidak dicatat di log nginx (format tanpa query).

### Putaran perbaikan 15 (2026-12-19, temuan cross-check putaran 13; sesuai spek)

- **H1 Komentar `terminate`.** Dijelaskan hubungan sebenarnya: batas `terminate` = 9 dtk (stopGrace 5 + killWait 3 + 1);
  `MaxStopDuration` (11 dtk) = batas itu + `logSettle` (closeLog) + margin 1 dtk.
- **H2 Refresh kedua yang menggantung dilepas.** `refreshFresh` kini melepas refresh barunya sendiri bila melewati
  `REFRESH_WAIT_MS` (`releaseRefresh`): `refreshing` dikosongkan (poll berikutnya memulai refresh baru, bukan menunggu
  promise macet) dan `refreshSeq` dinaikkan, sehingga hasil DAN galat refresh macet yang terlambat diabaikan dan tidak
  menimpa pesan aksi (mis. "Akses ... dicabut"). Pelepasan hanya bila `refreshing` masih refresh itu (dua
  `refreshFresh` serentak tidak saling melepas). Tes node: `TestUIRefreshFreshReleasesStuckSecondRefresh`,
  `TestUIRefreshFreshConcurrentCallersShareNewRefresh`; tiga mutasi (hapus `releaseRefresh(next)`, hapus `refreshSeq++`,
  hapus guard) masing-masing membuat tes gagal.

### Putaran perbaikan 16 (2026-12-19, temuan review akhir putaran 1-15; sesuai spek)

- **P3 Dialog Bagikan.** Nomor urut per pembukaan dialog (`shareSeq`; `openShare` dan event `close` menaikkannya). Respons
  "Buat link" yang tiba sesudah dialog ditutup atau berganti ke project lain tidak menampilkan URL-nya (hanya pesan "Link
  dibuat, tetapi dialog sudah ditutup; lihat daftar link aktif" dan refresh daftar), dan tidak mengubah tombol dialog yang
  baru. Tombol Buat link dimatikan selama request (klik ganda tidak lagi membuat dua link).
- **P4 Poll lama sesudah logout.** `showLogin()` memanggil `abandonRefreshes()` (`refreshing = null`, `refreshSeq++`), sehingga
  hasil dan galat poll yang masih jalan diabaikan dan tidak membuka UI lagi.
- **P7 Galat poll hilang saat pulih.** Pesan dari poll ditandai (`setMsg(text, true)`); refresh sukses berikutnya
  (`clearPollMsg`) menghapus HANYA pesan bertanda itu. Pesan aksi pemilik (tanpa tanda) tidak ikut terhapus.
- **P5 INSTALL.** Pemeriksaan `nginx -T | grep default_server` dan penghapusan `sites-enabled/default` dipindah ke langkah 6,
  SEBELUM `nginx -t` (contoh konfigurasi sudah berisi catch-all, jadi urutan lama gagal di Debian/Ubuntu); langkah 7
  merujuknya dan menutup dengan `nginx -t && systemctl reload nginx`.
- **P6 Angka durasi.** Komentar `app.js` dan butir G1 spek disamakan dengan `runner.go` (Stop ~11 dtk, Restart ~21 dtk).
- **Tes.** `TestUIShareDialogIgnoresLateResponseAndDoubleClick`, `TestUIShowLoginAbandonsRefreshes` (juga memeriksa isi
  `showLogin`), `TestUIPollErrorClearsOnRecoveryButActionMessageStays`. Semua skrip node dibungkus `guardJS`: skrip yang
  berhenti diam-diam (promise tak pernah selesai, node keluar 0) dihitung GAGAL; ini menemukan satu tes yang semula lolos
  walau mutasinya aktif. Delapan mutasi (hapus `abandonRefreshes`, hapus cek `mine`, hapus cek busy, `setBusy` tanpa
  guard, `fail` tanpa guard, `clearPollMsg` selalu menghapus, hapus `clearPollMsg`, galat poll tanpa tanda) masing-masing
  membuat tes gagal.
- **Menunggu keputusan pemilik, SENGAJA tidak dikerjakan:** P1 (port yang dilewati tidak punya baris manual bila listener
  hanya di `::1` atau `0.0.0.0`, jadi tak bisa dicabut lewat baris sendiri) dan P2 (cabut lintas project saat kedua project
  berhenti dan keduanya memiliki port riwayat yang sama). KEDUANYA diputuskan pemilik pada 2026-12-19 (K3 dan K4,
  putaran 17); K3 kemudian digantikan oleh penghapusan aturan "lewati" di putaran 18 (R2).

### Putaran perbaikan 17 (2026-12-19, dua keputusan pemilik produk dan temuan review akhir)

**K3 (DIGANTI di putaran 18, R2).** Syarat `discover.Eligible` untuk melewati port riwayat ikut dihapus bersama aturan "lewati"
(lihat putaran 18). Bagian K3 yang masih berlaku: bila beberapa soket memakai satu port, soket berproject menang atas yang
tanpa project (diperluas ke `discover.Eligible` dan `Lookup` di putaran 18, S2).

**K4 (disetujui pemilik produk 2026-12-19): cabut per port DAN project.** Tombol "Cabut semua akses" di baris project
mengirim `{"project": <nama folder>}` ke `POST /api/ports/{port}/revoke-all`; server mencocokkan `links.project`
(jalur cwd penuh) dengan folder project di `projects_root` (jalur itu sendiri atau subfoldernya `dir/...`; `dir` sudah
jalur nyata hasil `projects.Resolve`): `Store.RevokeByPortAndProject`, `links.Service.RevokeProject`. (Putaran 18, R1: juga
dengan nama project tercatat, diisi lewat pemilik listener berdasar grup proses, putaran 19; R6: tanpa `EvalSymlinks` di service.) Awalan nama mirip
(`app` vs `appx`) tidak cocok; folder tak dikenal -> 404 tanpa mencabut apa pun; project tanpa link -> `revoked: 0`.
Baris manual dan body `{}` tetap per port (semua link di port itu). Alasan: port listen tidak unik antar project, dan
mencabut dari baris A tidak boleh mematikan link B yang hanya kebetulan memakai port riwayat yang sama (risiko "cabut
lintas project" ditutup, termasuk saat kedua project berhenti). Batasan yang diketahui (DIPERSEMPIT di putaran 18, R1): app yang cwd-nya di luar folder
project kini tercabut lewat nama project yang tercatat di link; yang tetap tak tercabut dari baris project hanya link LAMA
(dibuat sebelum kolom nama ada) dan link server manual dengan cwd di luar folder. Jalur mencabutnya (putaran 19, T3;
baris manual TIDAK selalu ada: ia hanya tampil selama ada listener, jadi tak ada saat server berhenti): (a) link `share`:
tombol **Cabut** per link di daftar "Link aktif" (selalu tampil, juga saat server berhenti); (b) link `owner` (tak ada di
daftar): pakai baris manual port itu saat server listen lagi, tetapi baris manual hanya ada bila server di port itu dijalankan di luar Gate atau bukan port utama project yang berjalan (bila folder dijalankan dari Gate dan listen di port itu, port tampil sebagai baris PROJECT dan link lama ber-nama lain tidak tercabut dari sana); selain itu tunggu kedaluwarsa 24 jam atau `gate revoke-all`.
Batasan lain (putaran 20, V7; diketahui, perilaku tidak diubah): nama folder BUKAN identitas tetap. (a) Folder project
diganti namanya: link ber-nama lama (`project_name` = nama lama) dan cwd lama tak lagi cocok dengan folder mana pun, jadi
tak tercabut dari baris project mana pun; jalur cabutnya sama dengan link lama tanpa nama di atas: daftar "Link aktif"
(share), atau untuk link `owner` (tak ada di daftar): pakai baris manual port itu saat server listen lagi, tetapi baris manual hanya ada bila server di port itu dijalankan di luar Gate atau bukan port utama project yang berjalan (bila folder dijalankan dari Gate dan listen di port itu, port tampil sebagai baris PROJECT dan link lama ber-nama lain tidak tercabut dari sana); selain itu tunggu kedaluwarsa 24 jam atau `gate revoke-all`. (b) Folder BARU dengan nama yang sama dengan project lama: baris project barunya
mencabut di port yang sama link yang `project_name`-nya sama ATAU yang cwd-nya di jalur folder itu (link ber-
`project_name` kosong ikut tercabut lewat cwd). Cabut berlebih yang sempit: hanya port yang dicabut.
Butir spek "Cabut semua akses tepat sasaran" (putaran 2 butir 1) sudah diubah. Tes: `TestRevokeAllByProjectOnlyTouchesThatProjectsLinks`
(dua project, link A tidak tercabut saat cabut dari B; subfolder; nama mirip; tanpa link; 404; per port),
`TestRevokeByPortAndProject`, `TestUIRevokeAllSendsProjectOnlyFromProjectRows` (tes symlink service dipindah di putaran 18, R6).

Temuan reviewer (tiap klaim diverifikasi di kode lebih dulu):
- **Q1 TERKONFIRMASI.** Urutan upgrade `start devgate` lalu `reload nginx` memberi jeda tempat Gate sudah menerbitkan
  `__Host-gate_s` sementara nginx masih memakai map lama. INSTALL kini: `nginx -t` + reload nginx SEBELUM start devgate, dalam
  satu rantai `&&` (reload gagal -> Gate tetap mati).
- **Q2 TERKONFIRMASI.** Restart tanpa `commandId` memanggil `Runner.Status` (pindai `ss`, bisa sampai 10 dtk) hanya untuk
  membaca ID perintah yang tetap sejak Start. Ditambah `Runner.CommandID(project)` tanpa pindai. Tes: `TestCommandIDNeedsNoScan`
  dan penegasan `CommandID=1 Status=0` di tes restart.
- **Q3 TERKONFIRMASI.** `#msg` berada di luar `#app` (terlihat di layar login), dialog `showModal` tetap di atas login, dan
  `revokeLink`/share-create tidak menangani 401. Kini `showLogin` memanggil `dropPendingUi()` (batalkan refresh, naikkan
  `actionSeq` sehingga pesan `revokeAll` yang tertunda tak ditulis, kosongkan pesan, tutup dialog Bagikan dan custom) dan
  `actionError(e)` (401 -> `showLogin`) dipakai `revokeLink` dan galat share-create. (Catatan DIKOREKSI di putaran 18, S5a: semula tertulis dialog custom tidak diubah karena "401 bisa berarti password salah";
  itu keliru, `checkPassword` membalas 403 untuk password salah, jadi 401 di endpoint custom selalu sesi habis.) Tes: `TestUISessionExpiryDropsPendingUi` (lima mutasi masing-masing membuatnya gagal).
- **Q4 DITOLAK (tidak diubah).** nginx menurunkan huruf `Host` sebelum mencocokkan `server_name` regex dan mengisi `$host`,
  jadi `~` (case-sensitive) sudah cukup: e2e baru (i) memastikan `Host` berhuruf besar menghasilkan 200 dengan cookie sah,
  401 tanpa cookie, dan penukaran 302, sama dengan huruf kecil. Hanya tes e2e yang ditambah sebagai penjaga.
- **Q5 TERKONFIRMASI.** `inUse` hanya mengambil entri pertama; kini nama yang terbaca menimpa "(tanpa nama)". Tes di
  `TestStoppedProjectSkipsPortsInUseByOthers` (kasus `tengah`).

### Putaran perbaikan 18 (2026-12-19, keputusan pemilik produk dan temuan review atas putaran 16-17)

**R1 (keputusan pemilik 2026-12-19, disetujui pemilik produk): simpan nama project pada link.** Tabel `links` mendapat kolom
`project_name TEXT NOT NULL DEFAULT ''` (migrasi `ALTER TABLE` otomatis dan idempoten pada database lama; link lama bernama
kosong). Diisi saat link dibuat (share lewat `POST /api/links`, owner lewat `POST /api/open`) oleh `gate.projectNameFor`:
(1) pemilik listener 127.0.0.1 di port itu lewat grup proses (`Runner.ProjectOfPort`, putaran 19, lihat bawah), atau
(2) project yang folder-nya memuat cwd listener itu; tak diketahui -> kosong. Keduanya dari SATU snapshot listener
(satu scan). Pencabutan dari baris project (`RevokeProject`/`RevokeByPortAndProject`) mencocokkan cwd
(folder atau subfolder) ATAU nama project (nama kosong tak pernah cocok). Alasan: link untuk app yang cwd-nya di luar folder
project tidak lagi lolos dari tombol baris project. UI membaca `revoked` dari respons (jumlah dari server, juga untuk per port);
bila semua port berhasil tetapi total 0 menulis "Tidak ada akses aktif untuk dicabut." alih-alih mengaku "dicabut".
Batasan yang tersisa: link lama tanpa nama dan link server manual dengan cwd di luar folder; jalur cabutnya tiga (daftar
"Link aktif" untuk share; owner: baris manual hanya bila server di port itu bukan port utama project Gate yang berjalan; selain itu kedaluwarsa 24 jam atau `gate revoke-all`), lihat K4.
Tes: `TestRevokeByPortAndProjectName`, `TestOpenMigratesLinksWithoutProjectName`, `TestRevokeProjectMatchesCwdOrRecordedName`,
`TestLinkRecordsProjectName`, `TestRevokeAllByProjectMatchesRecordedNameOutsideFolder`, `TestCreateLinkRecordsProjectName`,
`TestUIRevokeLogic`.

**R2 (keputusan pemilik 2026-12-19, disetujui pemilik produk): hapus aturan "lewati".** Baris project mencabut link miliknya di
SEMUA port tetap + riwayat, tanpa melewati port yang dipakai project lain. `skippedPorts`, perhitungan `inUse`, teks UI "port
dilewati", dan tes terkait dihapus. Alasan: sejak K4 (putaran 17) pencabutan per port DAN project tidak bisa memutus link project
lain, jadi melewati port tak lagi melindungi apa pun dan hanya menambah kasus khusus. K1 (putaran 12) dan K3 (putaran 17)
digantikan; butir yang bertentangan (putaran 2 butir 1, catatan implementasi, G2) sudah diubah. `ports` dari `/api/folders`
kini selalu = port tetap + riwayat (tes `TestStoppedProjectPortsIncludeHistoryEvenIfInUse`). Risiko "stale data saat project lain
mulai listen" (M1 putaran 14) ikut berkurang: yang tercabut hanya link project yang diklik.

**R3 Nomor sesi UI (`uiEpoch`).** `dropPendingUi()` menaikkan `uiEpoch`; `guardEpoch()` ditangkap saat aksi dimulai dan dicek
sebelum menulis pesan atau me-refresh di tiga jalur: pesan pertama `revokeAll` (TIDAK memakai `actionSeq`; `reportRevoke`),
`late()` dialog Bagikan (`lateShare`), dan `folderAction` (`finishFolderAction`). Tulis ulang pesan revokeAll tetap memakai
`actionSeq` juga. Tes node `TestUIActionsFinishingAfterLoginScreenWriteNothing` (aksi yang selesai sesudah `showLogin`) dengan
tujuh mutasi; satu pemeriksaan (`alive()` pada tulis ulang) setara secara perilaku dengan `actionSeq++` di `dropPendingUi`
sehingga tidak ada mutasi yang membedakannya (pertahanan berlapis). Dilengkapi di putaran 19 (T4): `openProject`,
`revokeLink`, `customSubmit`, dan galat share-create juga menangkap `guardEpoch()` dan memakai `actionError(e, alive)` /
`customErrorMsg(e, alive)`; `folderAction` menyerahkan 401 ke `finishFolderAction`, yang mengecek `alive()` SEBELUM
`showLogin()`. Jadi 401 milik sesi lama yang tiba sesudah pemilik login lagi tidak menutup sesi yang baru.

**R4 Dokumen.** Komentar `app.js` ("per-port" -> per port dan project), butir "Aturan akses/Link owner" (spek), urutan upgrade
(stop devgate, `revoke-all`, reload nginx, baru start devgate; sesuai INSTALL dan Q1 putaran 17), dan checklist (butir cabut
per project, tanpa "dilewati", pesan netral, nama project, sesi habis) disinkronkan.

**R5 Field `project`.** Di body `revoke-all`, field tak ada = per port (perilaku lama); `null`, `""`, atau bukan string = 400
(tidak diam-diam jatuh ke per port yang lebih luas). Memakai `json.RawMessage` (bukan `*string`) karena `*string` tak bisa
membedakan field absen dari `null`. Tes: `TestRevokeAllProjectFieldValidation`.

**R6 Tanpa `EvalSymlinks` di service.** `links.Service.RevokeProject` tidak lagi menyelesaikan symlink: `dir` sudah jalur nyata
dari `projects.Resolve`. Tes symlink dipindah ke handler (`TestRevokeAllByProjectViaSymlinkInsideRoot`: symlink di dalam
`projects_root`).

**S2 (review Gemini) `Eligible`/`Lookup`.** Bila satu port punya beberapa soket 127.0.0.1 dan yang pertama tanpa project, soket
berproject menggantikannya (`discover.Eligible`; `Lookup` memakai `lookupIn`). Tes: `TestEligibleAndLookupPreferSocketWithProject`.

**S4 Dialog Bagikan saat sesi habis.** `dropPendingUi()` memanggil `shareClosed()` sinkron (tidak menunggu event `close` yang
asinkron); `lateShare` hanya menulis `#msg` bila `actionSeq` masih sama dengan saat klik dan `#app` tidak tersembunyi, dan
tetap me-refresh agar link baru muncul.

**S5a (koreksi spek, 2026-12-19; disetujui pemilik produk lewat perintah memperbaiki semua temuan sesuai spek).** Catatan Q3
putaran 17 yang menyebut 401 di dialog custom "bisa berarti password salah" KELIRU: `checkPassword` membalas 403 untuk password
salah. Niat spek tetap: sesi habis menutup dialog dan membuka layar login. Kini `customSubmit` memakai `customErrorMsg(e, alive)` (galat dari sesi yang sudah berganti diabaikan, putaran 19):
401 -> `showLogin()` (tanpa pesan), selain itu (termasuk 403) pesan di `#custom-msg`. Tes: `TestUICustomSubmitTreatsOnly401AsSessionExpiry`,
`TestUISessionExpiryDropsPendingUi`.

### Putaran perbaikan 19 (2026-12-19, review atas putaran 18)

**T1+T2 (keputusan pemilik 2026-12-19, disetujui pemilik produk): pemilik port dicari lewat grup proses listener.**
`projectNameFor` putaran 18 menebak dari `Status.Port` (satu port per project) dan menerima state `blocked`. Akibatnya
link B di `127.0.0.1:5173` bisa tercatat bernama A (A `blocked` di `[::1]:5173`), dan port kedua project multi-port
tak bernama. Diganti `Runner.ProjectOfPort(ls, port)`: hanya listener `127.0.0.1` di port itu (alamat lain tak bisa
dicapai nginx), PID-nya dipetakan ke project lewat PGID (`syscall.Getpgid`, sama dengan `statusOf`) pada project yang
belum exited; tanpa `Status.Port`, tanpa `blocked`. `projectNameFor` memindai SEKALI: `ProjectOfPort` dulu, lalu cwd
(`discover.Eligible` memilih soket berproject) dipetakan ke folder project. Alasan: nama tercatat dipakai mencabut link,
jadi salah nama bisa mencabut link project lain atau gagal mencabut. Batasan yang tersisa: server manual di luar folder
dan link lama tanpa nama (lihat K4); proses yang listen sesudah snapshot dan sebelum link dibuat tak dikenali (nama kosong,
link tetap sah). Tes: `TestProjectOfPortUsesProcessGroupOfLoopbackListener` (mutasi tanpa cek alamat terbunuh; tanpa
`!finished()` setara karena proses yang berhenti gagal `Getpgid`), `TestProjectNameFromListenerOwnerNotStatusPort`
(::1 + 127.0.0.1: link B tak bernama A dan tak tercabut dari baris A; port kedua `multi` bernama benar; port tak dikenal
runner kosong), `TestCreateLinkRecordsProjectName`.

**T3 Jalur cabut link lama tanpa nama saat server berhenti.** Ditulis di K4 dan R1 (di atas) dan di checklist: share lewat
daftar "Link aktif"; owner lewat baris manual saat server listen lagi, kedaluwarsa 24 jam, atau `gate revoke-all`. Klaim
"cabut lewat baris manual port itu" dihapus karena baris manual tak ada saat tak ada listener.

**T4** `uiEpoch` di semua jalur aksi pemilik (lihat R3 putaran 18, sudah diperluas). Tes
`TestUIStale401DoesNotCloseNewSession` (enam mutasi terbunuh).

**T5** Kolom `links.project_name` ditambahkan ke "Model data". **T6** Komentar tes folder tak lagi menyebut "port yang dilewati".

### Putaran perbaikan 20 (2026-12-19, review Fable atas putaran 18-19, semua Minor)

**V1** `openProject`: respons `/api/open` yang tiba sesudah sesi berganti menutup tab yang dibuka saat klik dan tidak
membuka url sesi lama (`finishOpen`, tes `TestUIOpenProjectAfterSessionChangeClosesTab`).
**V2** `projectNameFor` menolak dulu port di luar rentang atau yang diblokir (`cfg.PortAllowed`) sebelum memindai, jadi
port ditolak tak memicu `ss` atau `projects.Scan` (`TestCreateLinkRejectedPortDoesNotScan`). Satu snapshot untuk nama DAN
probe service TIDAK dikerjakan (probe milik `links.Service`, suntikan terpisah). Batasan dua arah yang diketahui: antara
scan nama (`projectNameFor`) dan scan probe, project A bisa berhenti dan B mulai di port yang sama. Akibatnya: link
`project` (cwd) milik B tetapi `project_name` milik A (atau kosong). Jendela hanya milidetik; dampaknya pencabutan dari
baris A ikut mencabut link B itu (cabut berlebih sempit) atau baris B tak mengenalinya lewat nama (tetap dikenali lewat cwd).
**V3** `migrateLinkProjectName`: galat `duplicate column name` (dua proses `Open` bersamaan) dianggap sukses
(`addLinkProjectName`, tes `TestAddLinkProjectNameDuplicateColumnIsSuccess`).
**V4** Checklist: klaim `project_name` kosong untuk proses B hanya berlaku bila cwd B di LUAR folder project; bila cwd B di
folder project C, namanya C. (Dipersempit di putaran 21, W2: kosong hanya bila B server MANUAL, bukan dijalankan dari
Gate, dan cwd-nya di luar folder project mana pun; bila B dijalankan dari Gate, nama = project B lewat grup proses,
`ProjectOfPort`.)
**V5** Komentar `folders.go` tak lagi menyebut `inUse`. **V6** Catatan S5a memakai `customErrorMsg(e, alive)`.
**V7** (hanya dokumen; pemilik menyetujui pengerjaan temuan sesuai spek) batasan nama folder bukan identitas tetap
ditambahkan ke K4 (di atas) dan ke checklist.

### Putaran perbaikan 21 (2026-12-19, review Opus atas putaran 20, semua Minor)

**W1** `migrateListenPorts`: dua `Open` bersamaan pada database lama yang masih punya `project_listen_ports` -> yang kalah
gagal `no such table` karena yang menang sudah membuang tabelnya. Kini galat langkah pemindahan (`moveListenPorts`)
di-rollback lalu `sqlite_master` diperiksa ulang (`listenPortsRaceOK`): tabel lama sudah tidak ada = sukses; galat lain,
atau galat saat memeriksa ulang, dikembalikan. Tes `TestMigrateListenPortsRaceIsSuccess` (jalur galat tanpa tabel, galat
lain tetap dikembalikan, alur normal idempoten; mutasi pemeriksaan ulang terbunuh). Dua proses `Open` sungguhan
diuji di putaran 22 (X2): goroutine `Open` bersamaan pada satu berkas (lihat "Putaran perbaikan 22").
**W2** Spek (V4) dan checklist: `project_name` kosong hanya bila B server manual dan cwd-nya di luar folder project mana pun.
**W3** Spek (K4, catatan V7) dan checklist: folder baru bernama sama mencabut link ber-`project_name` itu ATAU ber-cwd di
jalurnya; jalur cabut link `owner` untuk folder yang diganti nama disebut.
**W4** Checklist: butir uji manual "Buka" dengan respons sukses sesudah logout (tab kosong tertutup, URL tidak dibuka).

### Putaran perbaikan 22 (2026-12-19, review Opus atas putaran 21, 2 Minor)

**X1** (dokumen) Jalur cabut link `owner` lewat baris manual tidak selalu ada: baris manual hanya muncul bila port itu bukan
port utama project yang running/blocked (`folders.go`). Folder Y (ganti nama dari X) yang dijalankan dari Gate dan listen
di port itu tampil sebagai baris project Y, dan link lama ber-nama X tidak tercabut dari sana. Syarat ditambahkan ke K4
(butir link lama tanpa nama dan "Batasan lain" (a)), ke R1, dan ke checklist: baris manual hanya ada bila server di port itu
dijalankan di luar Gate atau bukan port utama project yang berjalan; selain itu tunggu kedaluwarsa 24 jam atau
`gate revoke-all`. Kode tidak diubah.
**X2** (tes) `TestConcurrentOpenOnOldListenPortsDB`: 60 putaran x 6 goroutine `Open` bersamaan pada satu berkas DB lama
(ada `project_listen_ports`); semuanya harus sukses dan riwayat port tetap ada. Mutasi `return moveListenPorts(db)` (tanpa
`listenPortsRaceOK`) membuat tes gagal ("no such table") di 3 dari 3 percobaan; kode benar lolos 20 kali berturut-turut
(`-count=20`, masing-masing 60 putaran). Sifatnya peluang untuk menangkap bug (bisa meleset di mesin lain), tetapi tidak
boleh gagal pada kode benar.

### Keamanan (poin yang wajib dipenuhi)

- Token dihapus dari URL lewat redirect; `Referrer-Policy: no-referrer` pada respons penukaran;
  token tidak dicatat di log nginx (pakai format log yang tidak memuat query untuk host dev).
- Rentang port allow-list dan blokir eksplisit untuk port sistem/database.
- Auth service hanya di 127.0.0.1; header host/port dari klien tidak dipercaya.
- Penerima link mendapat akses penuh ke app dev (termasuk panel admin/debug tanpa login).
  Antarmuka Bagikan menampilkan peringatan ini.

### Hal yang diserahkan ke pembangun

- Format log nginx dan lokasi file konfigurasi.
- Tata letak UI gate (sederhana; satu halaman).
- Catatan per framework: server dev yang memeriksa Host (mis. Vite `server.allowedHosts`, Laravel
  trusted proxies) perlu diatur. Usulan bawaan: nginx meneruskan Host asli.
- Cara menjalankan service (systemd) dan dokumen pemasangan.

### Pengujian yang diharapkan

- Unit: pembuatan/penukaran token, kedaluwarsa 24 jam, pencabutan, kecocokan port-host.
- Integrasi dengan nginx: HTTP biasa, websocket, link kedaluwarsa, link dicabut, port di luar
  rentang, cookie dari port lain ditolak.
- Checklist manual: buka dari PC, bagikan ke browser lain, cabut lalu muat ulang.
