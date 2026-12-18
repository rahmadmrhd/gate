# Gate (nama sementara)

Auth service Go + nginx wildcard untuk membuka server dev di VPS dari PC, dengan link bagikan 24 jam yang bisa dicabut.

- Spek: `docs/superpowers/specs/2026-12-18-dev-gate-design.md`. Rencana: `docs/superpowers/plans/2026-12-18-dev-gate.md`.
- Go ada di `~/.local/go/bin` (tidak di PATH): `export PATH=$HOME/.local/go/bin:$PATH`.
- Tes: `go test ./... && go vet ./...`.
- Bahasa dokumen dan komentar: Indonesia dengan kata sehari-hari; istilah teknis tetap Inggris.
- Jangan commit/push kecuali diminta orchestrator. Jangan baca atau tulis secret.
