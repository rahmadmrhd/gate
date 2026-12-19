package web

import (
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"devgate/internal/runner"
)

// block mengambil teks antara "// BEGIN <name>" dan "// END <name>" di app.js.
func block(t *testing.T, src, name string) string {
	t.Helper()
	i, j := strings.Index(src, "// BEGIN "+name), strings.Index(src, "// END "+name)
	if i < 0 || j < i {
		t.Fatalf("blok %s tidak ditemukan di app.js", name)
	}
	return src[i:j]
}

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
	js := block(t, src, "timeouts") + src[i:i+j+3] + `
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
  // Batas waktu yang dipakai disebut di pesan (G1): Stop 15 dtk, Restart 30 dtk, lainnya 8 dtk.
  globalThis.fetch = async () => { throw te(); };
  await assert.rejects(api('POST', '/x', {}, actionTimeoutMs('restart')), /batas waktu 30 detik/);
  await assert.rejects(api('POST', '/x', {}, actionTimeoutMs('stop')), /batas waktu 15 detik/);
  await assert.rejects(api('POST', '/x', {}, actionTimeoutMs('start')), /batas waktu 8 detik/);
  await assert.rejects(api('GET', '/x'), /batas waktu 8 detik/);
})().catch((e) => { console.error(e); process.exit(1); });
`
	if out, err := exec.Command(node, "-e", js).CombinedOutput(); err != nil {
		t.Fatalf("api() gagal: %v\n%s", err, out)
	}
}

// Putaran 13, G1: batas waktu UI untuk Stop/Restart harus di atas lama maksimum di server, dan di atas batas GET.
func TestUITimeoutsExceedServerLimits(t *testing.T) {
	b, err := uiFS.ReadFile("ui/app.js")
	if err != nil {
		t.Fatal(err)
	}
	src := string(b)
	ms := func(name string) time.Duration {
		m := regexp.MustCompile(`const ` + name + ` = (\d+);`).FindStringSubmatch(src)
		if m == nil {
			t.Fatalf("konstanta %s tidak ditemukan", name)
		}
		n, _ := strconv.Atoi(m[1])
		return time.Duration(n) * time.Millisecond
	}
	if got := ms("STOP_TIMEOUT_MS"); got <= runner.MaxStopDuration {
		t.Errorf("STOP_TIMEOUT_MS %v harus > runner.MaxStopDuration %v", got, runner.MaxStopDuration)
	}
	if got := ms("RESTART_TIMEOUT_MS"); got <= runner.MaxRestartDuration {
		t.Errorf("RESTART_TIMEOUT_MS %v harus > runner.MaxRestartDuration %v", got, runner.MaxRestartDuration)
	}
	if !strings.Contains(src, "const REFRESH_WAIT_MS = API_TIMEOUT_MS + ") {
		t.Error("REFRESH_WAIT_MS harus diturunkan dari API_TIMEOUT_MS (> timeout GET)")
	}
	if !strings.Contains(src, "actionTimeoutMs(action)") {
		t.Error("folderAction harus memakai actionTimeoutMs(action)")
	}
}

// Putaran 13, G3: refresh yang menggantung dilepas setelah batas tunggu, refresh berikutnya benar-benar baru,
// dan penyelesaian refresh lama tidak menghapus refresh yang lebih baru.
func TestUIRefreshFreshReleasesStaleRefresh(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node tidak ada")
	}
	b, err := uiFS.ReadFile("ui/app.js")
	if err != nil {
		t.Fatal(err)
	}
	js := "const REFRESH_WAIT_MS = 30;\nlet calls = 0, releaseStale;\n" +
		"function doRefresh() { calls++; if (calls === 1) return new Promise((r) => { releaseStale = r; }); return Promise.resolve(); }\n" +
		block(t, string(b), "refresh-logic") + `
const assert = require('assert');
(async () => {
  refresh();                                   // refresh #1 menggantung
  assert.strictEqual(calls, 1);
  await refreshFresh();                        // menunggu #1 sampai batas, melepasnya, lalu refresh baru (#2)
  assert.strictEqual(calls, 2, 'refresh kedua harus benar-benar baru');
  assert.strictEqual(refreshing, null, 'tidak ada refresh tersisa setelah #2 selesai');
  refresh();                                   // refresh #3 sedang berjalan...
  const p3 = refreshing;
  releaseStale();                              // ...saat #1 yang basi akhirnya selesai
  await new Promise((r) => setTimeout(r, 5));
  assert.strictEqual(refreshing === null || refreshing === p3, true);
  // Tanpa refresh berjalan: tepat satu refresh baru.
  await within(refreshing);
  const before = calls;
  await refreshFresh();
  assert.strictEqual(calls, before + 1);
})().catch((e) => { console.error(e); process.exit(1); });
`
	if out, err := exec.Command(node, "-e", js).CombinedOutput(); err != nil {
		t.Fatalf("refreshFresh gagal: %v\n%s", err, out)
	}
}
