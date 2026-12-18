# Gate (nama sementara)

Buka server dev di VPS dari PC lewat satu halaman: daftar project di folder `projects`, jalankan atau
hentikan dari browser, buka lewat `PORT-dev.domainmu.com`, dan bagikan link 24 jam yang bisa dicabut.

- Auth service Go (satu binary, SQLite) di belakang nginx wildcard.
- Login pemilik: password + TOTP. Link bagikan terikat ke port dan nama project.
- Hanya server yang bind ke `127.0.0.1` yang tampil dan bisa diakses (`0.0.0.0` dan `::1` diblokir).

Pemasangan: [docs/INSTALL.md](docs/INSTALL.md). Spek: [docs/superpowers/specs/](docs/superpowers/specs/).
Uji manual: [docs/e2e-checklist.md](docs/e2e-checklist.md). Uji otomatis nginx + gate: `bash scripts/e2e-nginx.sh`.

Peringatan: sesi pemilik bisa menjalankan perintah di VPS. Jangan membagikan link ke pihak yang tidak dipercaya.
