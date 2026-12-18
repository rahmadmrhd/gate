#!/usr/bin/env bash
# Bagi package Go ke N shard (round-robin) dan cetak JSON: [{"id":1,"pkgs":"a b"},...].
# shortcut: pembagian per jumlah package, bukan per durasi tes; ganti ke data durasi bila satu package mendominasi.
set -euo pipefail
N="${1:-4}"
mapfile -t pkgs < <(go list ./... 2>/dev/null | sort || true)
total=${#pkgs[@]}
if [ "$total" -eq 0 ]; then echo '[]'; exit 0; fi
[ "$total" -lt "$N" ] && N=$total
for ((i = 0; i < N; i++)); do
  list=()
  for ((j = i; j < total; j += N)); do list+=("${pkgs[j]}"); done
  jq -n -c --argjson id "$((i + 1))" --arg pkgs "${list[*]}" '{id: $id, pkgs: $pkgs}'
done | jq -s -c .
