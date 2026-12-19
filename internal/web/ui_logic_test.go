package web

import (
	"os/exec"
	"strings"
	"testing"
)

// Uji logika murni UI (blok pure-skipped di app.js) lewat node; dilewati bila node tidak ada.
func TestUISkippedPortsLogic(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node tidak ada")
	}
	b, err := uiFS.ReadFile("ui/app.js")
	if err != nil {
		t.Fatal(err)
	}
	src := string(b)
	i, j := strings.Index(src, "// BEGIN pure-skipped"), strings.Index(src, "// END pure-skipped")
	if i < 0 || j < i {
		t.Fatal("blok pure-skipped tidak ditemukan di app.js")
	}
	js := src[i:j] + `
const assert = require('assert');
const sk = [{ port: 3010, by: 'lain' }, { port: 3011, by: '(tanpa nama)' }];
assert.strictEqual(skippedText([]), '');
assert.strictEqual(skippedText(null), '');
assert.strictEqual(skippedText(sk), 'Port 3010 dilewati (sedang dipakai lain); Port 3011 dilewati (sedang dipakai (tanpa nama))');
assert.strictEqual(revokeConfirmText([3002], []), 'Cabut semua akses ke port 3002?');
assert.strictEqual(revokeConfirmText([3002, 3003], undefined), 'Cabut semua akses ke port 3002, 3003?');
const c = revokeConfirmText([3002], [sk[0]]);
assert.ok(c.startsWith('Cabut semua akses ke port 3002?\n'), c);
assert.ok(c.includes('Port 3010 dilewati (sedang dipakai lain)'), c);
assert.strictEqual(revokeConfirmText([], [sk[0]]).split('\n')[0], 'Tidak ada port yang bisa dicabut.');
// revokePortsOf: ports server menang; cadangan [port] hanya tanpa port yang dilewati.
assert.deepStrictEqual(revokePortsOf(3002, [3002, 3003], []), [3002, 3003]);
assert.deepStrictEqual(revokePortsOf(3002, [], []), [3002]);
assert.deepStrictEqual(revokePortsOf(3002, undefined, undefined), [3002]);
assert.deepStrictEqual(revokePortsOf(3030, [], [{ port: 3030, by: 'lain' }]), []);
assert.deepStrictEqual(revokePortsOf(0, [], []), []);
`
	cmd := exec.Command(node, "-e", js)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("logika UI gagal: %v\n%s", err, out)
	}
}

// Putaran 12, O3: batas waktu saat membaca body bukan "tanpa body"; hanya body kosong yang ditelan.
func TestUIApiBodyTimeoutIsError(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node tidak ada")
	}
	b, err := uiFS.ReadFile("ui/app.js")
	if err != nil {
		t.Fatal(err)
	}
	src := string(b)
	i := strings.Index(src, "async function api(")
	j := strings.Index(src[i:], "\n}\n")
	if i < 0 || j < 0 {
		t.Fatal("fungsi api tidak ditemukan di app.js")
	}
	js := "const API_TIMEOUT_MS = 8000;\n" + src[i:i+j+3] + `
const assert = require('assert');
const mk = (ok, json) => { globalThis.fetch = async () => ({ ok, status: ok ? 200 : 500, json }); };
(async () => {
  const te = () => { const e = new Error('t'); e.name = 'TimeoutError'; return e; };
  mk(true, async () => { throw te(); });
  await assert.rejects(api('GET', '/x'), /server tidak menjawab \(batas waktu 8 detik\)/);
  mk(true, async () => { throw new SyntaxError('kosong'); });
  assert.strictEqual(await api('POST', '/x', {}), null);        // body kosong ditelan
  mk(true, async () => ({ a: 1 }));
  assert.deepStrictEqual(await api('GET', '/x'), { a: 1 });
  mk(false, async () => ({ error: 'gagal' }));
  await assert.rejects(api('GET', '/x'), /gagal/);
})().catch((e) => { console.error(e); process.exit(1); });
`
	if out, err := exec.Command(node, "-e", js).CombinedOutput(); err != nil {
		t.Fatalf("api() gagal: %v\n%s", err, out)
	}
}
