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

// Uji logika murni UI (blok revoke-logic di app.js) lewat node; dilewati bila node tidak ada.
func TestUIRevokeLogic(t *testing.T) {
	js := block(t, appJS(t), "revoke-logic") + `
const assert = require('assert');
assert.strictEqual(revokeConfirmText([3002], undefined), 'Cabut semua akses ke port 3002?');
assert.strictEqual(revokeConfirmText([3002, 3003]), 'Cabut semua akses ke port 3002, 3003?');
assert.strictEqual(revokeConfirmText([5173], 'app-a'), 'Cabut semua akses ke port 5173 (hanya link project app-a)?');
assert.strictEqual(revokeConfirmText([], 'app-a'), 'Tidak ada port yang bisa dicabut.');
// revokePortsOf: ports server menang; cadangan [port] bila tak ada.
assert.deepStrictEqual(revokePortsOf(3002, [3002, 3003]), [3002, 3003]);
assert.deepStrictEqual(revokePortsOf(3002, []), [3002]);
assert.deepStrictEqual(revokePortsOf(3002, undefined), [3002]);
assert.deepStrictEqual(revokePortsOf(0, []), []);
// Tombol di baris project mengirim nama folder; baris manual mengirim {}.
assert.deepStrictEqual(revokeBody('app-a'), { project: 'app-a' });
assert.deepStrictEqual(revokeBody(undefined), {});
assert.deepStrictEqual(revokeBody(''), {});
// revokeSummary (R1): 0 link dicabut -> pesan netral; jumlah tak diketahui -> "dicabut" seperti biasa.
const ok = (n) => ({ ok: true, revoked: n });
assert.strictEqual(revokeSummary([5173], [ok(0)]), 'Tidak ada akses aktif untuk dicabut.');
assert.strictEqual(revokeSummary([5173, 5174], [ok(0), ok(0)]), 'Tidak ada akses aktif untuk dicabut.');
assert.strictEqual(revokeSummary([5173, 5174], [ok(0), ok(2)]), 'Akses ke port 5173, 5174 dicabut.');
assert.strictEqual(revokeSummary([5173], [ok(1)]), 'Akses ke port 5173 dicabut.');
assert.strictEqual(revokeSummary([5173], [{ ok: true }]), 'Akses ke port 5173 dicabut.', 'tanpa angka dari server');
assert.strictEqual(revokeSummary([3000, 4000], [ok(1), { ok: false, message: 'mati' }]), 'Gagal mencabut port 4000 (mati); berhasil: 3000.');
assert.strictEqual(revokeSummary([3000], [{ ok: false }]), 'Gagal mencabut port 3000 (galat).');
`
	runNode(t, js)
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
	if out, err := exec.Command(node, "-e", guardJS(js)).CombinedOutput(); err != nil {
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

// Putaran 13 G3 + putaran 14 M2/M3: refresh yang menggantung dilepas; refresh berikutnya benar-benar baru; hasil dan
// galat refresh lama diabaikan; selesainya refresh lama tidak menghapus refresh yang lebih baru.
func TestUIRefreshFreshReleasesStaleRefresh(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node tidak ada")
	}
	b, err := uiFS.ReadFile("ui/app.js")
	if err != nil {
		t.Fatal(err)
	}
	js := "const REFRESH_WAIT_MS = 30;\n" + `
let loads = 0; const hang = new Set([1, 3, 4]); const ctl = {}; const applied = [];
function loadAll() {
  const n = ++loads;
  if (hang.has(n)) return new Promise((res, rej) => { ctl[n] = { res, rej }; });
  return Promise.resolve({ id: n });
}
function applyRefresh(d) { applied.push(d.id); }
const errors = []; const msgEl = { set textContent(v) { if (v) errors.push(v); }, get textContent() { return ''; } };
const $ = () => msgEl; let loggedOut = 0; function showLogin() { loggedOut++; abandonRefreshes(); }
` + block(t, string(b), "msg-logic") + block(t, string(b), "refresh-logic") + `
const assert = require('assert');
const tick = (ms = 5) => new Promise((r) => setTimeout(r, ms));
(async () => {
  refresh();                                   // #1 menggantung
  assert.strictEqual(loads, 1);
  await refreshFresh();                        // menunggu #1 sampai batas, melepasnya, lalu refresh baru (#2)
  assert.strictEqual(loads, 2, 'refresh kedua harus benar-benar baru');
  assert.deepStrictEqual(applied, [2]);
  assert.strictEqual(refreshing, null);

  refresh();                                   // #3 menggantung dan kini menjadi refresh berjalan
  const p3 = refreshing;
  assert.strictEqual(loads, 3);
  ctl[1].res({ id: 1 });                       // #1 yang basi akhirnya selesai
  await tick();
  assert.strictEqual(refreshing, p3, 'selesainya refresh lama tidak boleh menghapus refresh yang lebih baru');
  assert.deepStrictEqual(applied, [2], 'hasil refresh lama harus diabaikan');
  ctl[3].res({ id: 3 });
  await tick();
  assert.deepStrictEqual(applied, [2, 3]);
  assert.strictEqual(refreshing, null);

  refresh();                                   // #4 menggantung
  await refreshFresh();                        // dilepas; #5 berhasil
  assert.deepStrictEqual(applied, [2, 3, 5]);
  ctl[4].rej(new Error('galat lama'));         // galat refresh lama: diabaikan
  await tick();
  assert.deepStrictEqual(errors, [], 'galat refresh lama harus diabaikan');

  // Tanpa refresh berjalan: tepat satu refresh baru.
  const before = loads;
  await refreshFresh();
  assert.strictEqual(loads, before + 1);
})().catch((e) => { console.error(e); process.exit(1); });
`
	if out, err := exec.Command(node, "-e", guardJS(js)).CombinedOutput(); err != nil {
		t.Fatalf("refreshFresh gagal: %v\n%s", err, out)
	}
}

// Putaran 15, H2: refresh KEDUA (yang dibuat refreshFresh sendiri) yang menggantung juga dilepas: poll berikutnya
// memulai refresh baru, dan hasil/galat refresh macet yang terlambat tidak menimpa apa pun.
func TestUIRefreshFreshReleasesStuckSecondRefresh(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node tidak ada")
	}
	b, err := uiFS.ReadFile("ui/app.js")
	if err != nil {
		t.Fatal(err)
	}
	js := "const REFRESH_WAIT_MS = 30;\n" + `
let loads = 0; const hang = new Set([1]); const ctl = {}; const applied = [];
function loadAll() {
  const n = ++loads;
  if (hang.has(n)) return new Promise((res, rej) => { ctl[n] = { res, rej }; });
  return Promise.resolve({ id: n });
}
function applyRefresh(d) { applied.push(d.id); }
const errors = []; const msgEl = { set textContent(v) { if (v) errors.push(v); }, get textContent() { return ''; } };
const $ = () => msgEl; let loggedOut = 0; function showLogin() { loggedOut++; abandonRefreshes(); }
` + block(t, string(b), "msg-logic") + block(t, string(b), "refresh-logic") + `
const assert = require('assert');
const tick = (ms = 5) => new Promise((r) => setTimeout(r, ms));
(async () => {
  await refreshFresh();                        // tanpa refresh berjalan: refresh baru (#1) menggantung
  assert.strictEqual(loads, 1);
  assert.strictEqual(refreshing, null, 'refresh macet harus dilepas setelah batas tunggu');
  refresh();                                   // poll berikutnya: refresh BARU, bukan ikut menunggu yang macet
  assert.strictEqual(loads, 2, 'poll berikutnya harus memulai refresh baru');
  await tick();
  assert.deepStrictEqual(applied, [2]);
  ctl[1].rej(new Error('galat macet'));        // galat refresh macet yang terlambat
  await tick();
  assert.deepStrictEqual(errors, [], 'galat refresh macet tidak boleh menimpa pesan');
  assert.deepStrictEqual(applied, [2]);

  // Galat/hasil refresh macet yang tiba SEBELUM ada refresh baru (nomor urut belum dinaikkan oleh refresh()) juga
  // harus diabaikan: itu tugas releaseRefresh.
  hang.add(3); hang.add(4);
  await refreshFresh();                        // #3 menggantung lalu dilepas
  assert.strictEqual(loads, 3);
  ctl[3].rej(new Error('galat macet #3'));
  await tick();
  assert.deepStrictEqual(errors, [], 'galat refresh macet (tanpa refresh baru) harus diabaikan');
  await refreshFresh();                        // #4 menggantung lalu dilepas
  ctl[4].res({ id: 4 });
  await tick();
  assert.deepStrictEqual(applied, [2], 'hasil refresh macet (tanpa refresh baru) harus diabaikan');
})().catch((e) => { console.error(e); process.exit(1); });
`
	if out, err := exec.Command(node, "-e", guardJS(js)).CombinedOutput(); err != nil {
		t.Fatalf("refresh kedua gagal: %v\n%s", err, out)
	}
}

// Putaran 15, H2: dua refreshFresh serentak menunggu refresh lama yang sama; yang kedua tidak boleh melepas refresh
// baru milik yang pertama (guard `refreshing === p` di releaseRefresh).
func TestUIRefreshFreshConcurrentCallersShareNewRefresh(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node tidak ada")
	}
	b, err := uiFS.ReadFile("ui/app.js")
	if err != nil {
		t.Fatal(err)
	}
	js := "const REFRESH_WAIT_MS = 30;\n" + `
let loads = 0; const hang = new Set([1, 2]); const ctl = {};
function loadAll() {
  const n = ++loads;
  if (hang.has(n)) return new Promise((res, rej) => { ctl[n] = { res, rej }; });
  return Promise.resolve({ id: n });
}
function applyRefresh() {}
const errors = []; const msgEl = { set textContent(v) { if (v) errors.push(v); }, get textContent() { return ''; } };
const $ = () => msgEl; let loggedOut = 0; function showLogin() { loggedOut++; abandonRefreshes(); }
` + block(t, string(b), "msg-logic") + block(t, string(b), "refresh-logic") + `
const assert = require('assert');
const tick = (ms = 5) => new Promise((r) => setTimeout(r, ms));
(async () => {
  refresh();                                   // A (#1) menggantung
  const f1 = refreshFresh(), f2 = refreshFresh();
  ctl[1].res({ id: 1 });                       // A selesai: kedua pemanggil lanjut
  await tick();
  assert.strictEqual(loads, 2, 'kedua pemanggil harus berbagi refresh baru B (#2), bukan membuat #3');
  assert.notStrictEqual(refreshing, null, 'refresh B milik pemanggil pertama tidak boleh dilepas pemanggil kedua');
  await Promise.all([f1, f2]);                 // B menggantung -> dilepas setelah batas tunggu
  assert.strictEqual(loads, 2);
  assert.strictEqual(refreshing, null);
})().catch((e) => { console.error(e); process.exit(1); });
`
	if out, err := exec.Command(node, "-e", guardJS(js)).CombinedOutput(); err != nil {
		t.Fatalf("pemanggil serentak gagal: %v\n%s", err, out)
	}
}

// guardJS membungkus skrip node supaya skrip yang berhenti diam-diam (promise tak pernah selesai, node keluar 0)
// dihitung GAGAL: tes wajib mencapai akhir.
func guardJS(js string) string {
	pre := "let __done = false; process.on('exit', (c) => { if (!__done && c === 0) { console.error('skrip berhenti sebelum selesai'); process.exitCode = 1; } });\n"
	if strings.Contains(js, "})().catch(") {
		return pre + strings.Replace(js, "})().catch(", "})().then(() => { __done = true; }).catch(", 1)
	}
	return pre + js + "\n__done = true;\n"
}

// runNode menjalankan skrip node dan menggagalkan tes dengan keluarannya.
func runNode(t *testing.T, js string) {
	t.Helper()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node tidak ada")
	}
	if out, err := exec.Command(node, "-e", guardJS(js)).CombinedOutput(); err != nil {
		t.Fatalf("logika UI gagal: %v\n%s", err, out)
	}
}

func appJS(t *testing.T) string {
	t.Helper()
	b, err := uiFS.ReadFile("ui/app.js")
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// Putaran 16, P3: respons "Buat link" yang tiba sesudah dialog ditutup/berganti tidak menampilkan URL di dialog
// yang sekarang; tombol mati selama request (klik ganda tidak membuat dua link).
func TestUIShareDialogIgnoresLateResponseAndDoubleClick(t *testing.T) {
	js := block(t, appJS(t), "share-logic") + `
const assert = require('assert');
(async () => {
  let btn = false, shown = [], late = 0, fails = [], calls = 0; const pend = [];
  const ui = { busy: () => btn, setBusy: (b) => { btn = b; }, show: (u) => shown.push(u), late: () => late++, fail: (e) => fails.push(e.message) };
  const call = () => { calls++; return new Promise((res, rej) => pend.push({ res, rej })); };

  // 1) Klik ganda: request kedua ditolak selama yang pertama berjalan.
  shareOpened();
  const a = runShareCreate(call, ui); const a2 = runShareCreate(call, ui);
  assert.strictEqual(calls, 1, 'klik ganda tidak boleh membuat request kedua');
  await a2;
  assert.strictEqual(btn, true);
  pend[0].res({ url: 'URL-A' }); await a;
  assert.deepStrictEqual(shown, ['URL-A']); assert.strictEqual(btn, false);

  // 2) Dialog A ditutup sebelum respons tiba, dialog B dibuka dan membuat link sendiri: respons A yang terlambat
  //    tidak boleh menampilkan URL-nya di B dan tidak boleh menyalakan lagi tombol B yang sedang bekerja.
  shown = []; shareOpened();
  const b = runShareCreate(call, ui);          // pend[1] (A)
  shareClosed(); shareOpened(); btn = false;   // tutup A, buka B (openShare mengaktifkan tombol)
  const b2 = runShareCreate(call, ui);         // pend[2] (B), tombol mati
  assert.strictEqual(btn, true);
  pend[1].res({ url: 'URL-A2' }); await b;
  assert.deepStrictEqual(shown, [], 'URL project lain tidak boleh tampil');
  assert.strictEqual(late, 1);
  assert.strictEqual(btn, true, 'respons A yang terlambat tidak boleh menyalakan lagi tombol B');
  pend[2].res({ url: 'URL-B' }); await b2;
  assert.deepStrictEqual(shown, ['URL-B']);
  assert.strictEqual(btn, false);

  // 3) Galat terlambat diabaikan; galat tepat waktu ditampilkan.
  const c = runShareCreate(call, ui);          // pend[3]
  shareClosed();
  pend[3].rej(new Error('lambat')); await c;
  assert.deepStrictEqual(fails, []);
  shareOpened(); btn = false;                  // openShare mengaktifkan tombol lagi
  const d = runShareCreate(call, ui);          // pend[4]
  pend[4].rej(new Error('server mati')); await d;
  assert.deepStrictEqual(fails, ['server mati']);
  assert.strictEqual(btn, false);
  // Respons tanpa url = galat.
  const e = runShareCreate(call, ui);
  pend[5].res({}); await e;
  assert.deepStrictEqual(fails, ['server mati', 'respons server tidak valid']);
})().catch((e) => { console.error(e); process.exit(1); });
`
	runNode(t, js)
}

// Putaran 16, P4: sesudah logout/401 poll yang masih jalan tidak membuka UI lagi, dan showLogin memanggil
// abandonRefreshes.
func TestUIShowLoginAbandonsRefreshes(t *testing.T) {
	src := appJS(t)
	m := regexp.MustCompile(`(?s)function showLogin\(\) \{(.*?)\n\}`).FindStringSubmatch(src)
	if m == nil || !strings.Contains(m[1], "dropPendingUi()") {
		t.Fatalf("showLogin harus memanggil dropPendingUi(): %v", m)
	}
	if !strings.Contains(block(t, src, "session-logic"), "abandonRefreshes()") {
		t.Fatal("dropPendingUi harus memanggil abandonRefreshes()")
	}
	js := "const REFRESH_WAIT_MS = 30;\n" + `
let loads = 0; const ctl = {}; const applied = [];
function loadAll() { const n = ++loads; return new Promise((res, rej) => { ctl[n] = { res, rej }; }); }
function applyRefresh(d) { applied.push(d.id); }
const errors = []; const msgEl = { set textContent(v) { if (v) errors.push(v); }, get textContent() { return ''; } };
const $ = () => msgEl; function showLogin() { abandonRefreshes(); }
` + block(t, src, "msg-logic") + block(t, src, "refresh-logic") + `
const assert = require('assert');
const tick = (ms = 5) => new Promise((r) => setTimeout(r, ms));
(async () => {
  refresh();                                   // poll berjalan
  showLogin();                                 // logout saat poll masih jalan
  assert.strictEqual(refreshing, null);
  ctl[1].res({ id: 1 }); await tick();
  assert.deepStrictEqual(applied, [], 'hasil poll lama tidak boleh membuka UI lagi');
  refresh();                                   // poll baru setelah login ulang
  ctl[2].res({ id: 2 }); await tick();
  assert.deepStrictEqual(applied, [2]);
  refresh(); showLogin();
  ctl[3].rej(new Error('lama')); await tick();
  assert.deepStrictEqual(errors, [], 'galat poll lama juga diabaikan');
})().catch((e) => { console.error(e); process.exit(1); });
`
	runNode(t, js)
}

// Putaran 16, P7: galat poll hilang saat refresh sukses berikutnya; pesan aksi tidak ikut terhapus.
func TestUIPollErrorClearsOnRecoveryButActionMessageStays(t *testing.T) {
	src := appJS(t)
	js := "const REFRESH_WAIT_MS = 30;\n" + `
let fail = false; const applied = [];
function loadAll() { return fail ? Promise.reject(new Error('jaringan putus')) : Promise.resolve({ id: applied.length + 1 }); }
function applyRefresh(d) { applied.push(d.id); }
const msgEl = { textContent: '' }; const $ = () => msgEl; function showLogin() {}
` + block(t, src, "msg-logic") + block(t, src, "refresh-logic") + `
const assert = require('assert');
(async () => {
  fail = true; await refresh();
  assert.strictEqual(msgEl.textContent, 'jaringan putus');
  fail = false; await refresh();
  assert.strictEqual(msgEl.textContent, '', 'galat poll harus hilang setelah pulih');

  setMsg('Akses ke port 3000 dicabut.'); await refresh();
  assert.strictEqual(msgEl.textContent, 'Akses ke port 3000 dicabut.', 'pesan aksi tidak boleh terhapus refresh sukses');

  fail = true; await refresh();                // galat poll menimpa pesan aksi (perilaku lama)
  assert.strictEqual(msgEl.textContent, 'jaringan putus');
  setMsg('Jalankan gagal: x'); fail = false; await refresh();   // aksi menimpa galat poll lebih dulu
  assert.strictEqual(msgEl.textContent, 'Jalankan gagal: x', 'pesan aksi yang menimpa galat poll harus bertahan');
})().catch((e) => { console.error(e); process.exit(1); });
`
	runNode(t, js)
}

// Putaran 17, K4: baris project mengirim nama folder ke revoke-all; baris manual tidak.
func TestUIRevokeAllSendsProjectOnlyFromProjectRows(t *testing.T) {
	src := appJS(t)
	for _, want := range []string{
		"revokeAll(revokePorts, project)",
		"revokeBody(project)",
		"f.ports, f.name)",
	} {
		if !strings.Contains(src, want) {
			t.Errorf("app.js harus memuat %q", want)
		}
	}
	i := strings.Index(src, "function externalRow")
	j := strings.Index(src[i:], "\n}\n")
	if strings.Contains(src[i:i+j], "f.ports, f.name)") || strings.Count(src[i:i+j], "actionsFor(f.name, f.port, true, f.ports)") != 1 {
		t.Error("baris manual tidak boleh mengirim project")
	}
}

// Putaran 17, Q3: sesi habis (401) membersihkan semua yang tertunda dan aksi pemilik menangani 401.
func TestUISessionExpiryDropsPendingUi(t *testing.T) {
	src := appJS(t)
	// revokeLink dan galat share-create memakai actionError (401 -> showLogin).
	for _, name := range []string{"async function revokeLink", "fail: (e) =>"} {
		i := strings.Index(src, name)
		if i < 0 || !strings.Contains(src[i:min(len(src), i+400)], "actionError(e, alive)") {
			t.Fatalf("%s harus memakai actionError(e, alive)", name)
		}
	}
	js := block(t, src, "msg-logic") + block(t, src, "share-logic") + block(t, src, "session-logic") + `
const assert = require('assert');
const els = { msg: { textContent: '' }, 'share-dialog': { open: true, close() { this.open = false; } }, 'custom-dialog': { open: true, close() { this.open = false; } } };
const $ = (id) => els[id];
let abandoned = 0; function abandonRefreshes() { abandoned++; }
let login = 0; function showLogin() { login++; dropPendingUi(); }

// revokeAll: pesan sukses sudah tampil lalu refresh kena 401 -> layar login tidak boleh menyimpan pesan itu,
// dan penulisan ulang pesan yang tertunda (seq === actionSeq) tidak boleh terjadi.
const seq = startAction();
setMsg('Akses ke port 3000 dicabut.');
showLogin();
assert.strictEqual(els.msg.textContent, '', 'pesan aksi tidak boleh tersisa di layar login');
assert.notStrictEqual(seq, actionSeq, 'penulisan ulang pesan revokeAll harus dibatalkan');
assert.strictEqual(els['share-dialog'].open, false, 'dialog Bagikan harus ditutup');
assert.strictEqual(els['custom-dialog'].open, false, 'dialog custom harus ditutup');
assert.strictEqual(abandoned, 1);
// Dialog yang sudah tertutup tidak dipanggil close() lagi.
let closes = 0; els['share-dialog'] = { open: false, close() { closes++; } };
dropPendingUi(); assert.strictEqual(closes, 0);

// S4: dropPendingUi menaikkan shareSeq SINKRON (tanpa menunggu event close dialog).
{ const before = shareSeq; dropPendingUi(); assert.ok(shareSeq > before, 'shareClosed() harus dipanggil sinkron'); }
// S5a: customErrorMsg: 401 = sesi habis (layar login, tanpa pesan); 403 (password salah) dan lainnya = pesan.
login = 0;
const e401c = new Error('tidak login'); e401c.status = 401;
const live = () => true;
assert.strictEqual(customErrorMsg(e401c, live), null); assert.strictEqual(login, 1);
const e403 = new Error('password salah'); e403.status = 403;
assert.strictEqual(customErrorMsg(e403, live), 'password salah'); assert.strictEqual(login, 1);
assert.strictEqual(customErrorMsg(new Error('gagal'), live), 'gagal');

// actionError: 401 -> showLogin, selain itu pesan.
login = 0;
const e401 = new Error('tidak login'); e401.status = 401;
actionError(e401, live); assert.strictEqual(login, 1);
setMsg(''); actionError(new Error('gagal'), live);
assert.strictEqual(els.msg.textContent, 'gagal'); assert.strictEqual(login, 1);
`
	runNode(t, js)
}

// Putaran 18, S5a: customSubmit memakai customErrorMsg (401 = sesi habis -> showLogin; 403 = password salah -> pesan).
func TestUICustomSubmitTreatsOnly401AsSessionExpiry(t *testing.T) {
	src := appJS(t)
	i := strings.Index(src, "async function customSubmit")
	if i < 0 || !strings.Contains(src[i:min(len(src), i+900)], "customErrorMsg(e, alive)") {
		t.Fatal("customSubmit harus memakai customErrorMsg(e, alive)")
	}
}

// Putaran 18, R3: aksi yang menyelesaikan SESUDAH showLogin (sesi berganti) tidak menulis pesan ke layar login dan
// tidak me-refresh: pesan pertama revokeAll, late() dialog Bagikan, dan folderAction. Juga: tanpa logout, alur normal
// tetap menulis pesan (pesan pertama tidak bergantung pada actionSeq).
func TestUIActionsFinishingAfterLoginScreenWriteNothing(t *testing.T) {
	src := appJS(t)
	// Jalur nyata memakai helper-nya.
	for fn, want := range map[string]string{
		"async function revokeAll":    "reportRevoke(alive, seq,",
		"async function folderAction": "finishFolderAction(alive, err,",
		"late: () =>":                 "lateShare(alive, seq,",
	} {
		i := strings.Index(src, fn)
		if i < 0 || !strings.Contains(src[i:min(len(src), i+1500)], want) {
			t.Fatalf("%s harus memanggil %s", fn, want)
		}
		if !strings.Contains(src[max(0, i-1200):min(len(src), i+1500)], "guardEpoch()") {
			t.Fatalf("%s harus menangkap guardEpoch()", fn)
		}
	}
	js := block(t, src, "msg-logic") + block(t, src, "share-logic") + block(t, src, "session-logic") + `
const assert = require('assert');
const els = { msg: { textContent: '' }, app: { hidden: false }, 'share-dialog': { open: false }, 'custom-dialog': { open: false } };
const $ = (id) => els[id];
function abandonRefreshes() {}
function showLogin() { dropPendingUi(); }
let refreshes = 0; const refresh = async () => { refreshes++; };
const gate = () => { let go; const p = new Promise((r) => { go = r; }); return { p, go }; };
(async () => {
  // 1) revokeAll: respons tiba SESUDAH showLogin -> tak ada pesan dan tak ada refresh.
  let g = gate(); let alive = guardEpoch(); let seq = startAction();
  const r1 = g.p.then(() => reportRevoke(alive, seq, 'Akses ke port 3000 dicabut.', refresh));
  showLogin(); g.go(); await r1;
  assert.strictEqual(els.msg.textContent, ''); assert.strictEqual(refreshes, 0);

  // 2) Logout terjadi SESUDAH pesan pertama tampil tetapi selama refresh: tulis ulang dibatalkan.
  g = gate(); alive = guardEpoch(); seq = startAction();
  const r2 = reportRevoke(alive, seq, 'Akses ke port 3000 dicabut.', () => g.p);
  assert.strictEqual(els.msg.textContent, 'Akses ke port 3000 dicabut.', 'pesan pertama tampil segera');
  showLogin(); assert.strictEqual(els.msg.textContent, ''); g.go(); await r2;
  assert.strictEqual(els.msg.textContent, '', 'tulis ulang sesudah logout dilarang');

  // 3) Alur normal: pesan pertama ditulis walau actionSeq berubah oleh aksi lain tidak mempengaruhi pesan pertama.
  alive = guardEpoch(); seq = startAction(); refreshes = 0;
  startAction();                                       // aksi lain dimulai (actionSeq naik) sebelum hasil tiba
  await reportRevoke(alive, seq, 'pesan', async () => { refreshes++; });
  assert.strictEqual(els.msg.textContent, 'pesan', 'pesan pertama tidak memakai actionSeq');
  assert.strictEqual(refreshes, 1);
  setMsg(''); seq = startAction(); alive = guardEpoch();
  await reportRevoke(alive, seq, 'baru', async () => { startAction(); setMsg('aksi lain'); });
  assert.strictEqual(els.msg.textContent, 'aksi lain', 'tulis ulang dibatalkan oleh aksi yang lebih baru (actionSeq)');

  // 4) late() dialog Bagikan sesudah showLogin: diam. Tanpa logout: pesan + refresh.
  refreshes = 0; setMsg(''); alive = guardEpoch(); seq = startAction(); showLogin();
  lateShare(alive, seq, refresh); assert.strictEqual(els.msg.textContent, ''); assert.strictEqual(refreshes, 0);
  alive = guardEpoch(); seq = startAction(); lateShare(alive, seq, refresh);
  assert.ok(els.msg.textContent.startsWith('Link dibuat')); assert.strictEqual(refreshes, 1);
  // Aksi lain sudah dimulai sejak klik: pesan lama tidak boleh menimpa, tetapi refresh tetap jalan (link baru muncul).
  setMsg(''); alive = guardEpoch(); seq = startAction(); startAction(); refreshes = 0;
  lateShare(alive, seq, refresh); assert.strictEqual(els.msg.textContent, ''); assert.strictEqual(refreshes, 1);
  // UI tidak di layar utama (app tersembunyi): tanpa pesan.
  setMsg(''); alive = guardEpoch(); seq = startAction(); els.app.hidden = true; refreshes = 0;
  lateShare(alive, seq, refresh); assert.strictEqual(els.msg.textContent, ''); els.app.hidden = false;

  // 5) folderAction: selesai sesudah showLogin -> tak ada pesan galat/refresh; normal -> galat ditampilkan + refresh.
  refreshes = 0; setMsg(''); alive = guardEpoch(); showLogin();
  finishFolderAction(alive, new Error('gagal jalan'), refresh);
  assert.strictEqual(els.msg.textContent, ''); assert.strictEqual(refreshes, 0);
  alive = guardEpoch(); finishFolderAction(alive, new Error('gagal jalan'), refresh);
  assert.strictEqual(els.msg.textContent, 'gagal jalan'); assert.strictEqual(refreshes, 1);
  finishFolderAction(alive, null, refresh); assert.strictEqual(refreshes, 2);
})().catch((e) => { console.error(e); process.exit(1); });
`
	runNode(t, js)
}

// Putaran 19, T4: galat 401 dari sesi LAMA (alive() false) tidak boleh menutup sesi yang baru login, di semua jalur
// aksi pemilik (openProject, revokeLink, share-create, customSubmit, folderAction).
func TestUIStale401DoesNotCloseNewSession(t *testing.T) {
	src := appJS(t)
	for fn, want := range map[string][]string{
		"async function openProject":  {"guardEpoch()", "actionError(e, alive)"},
		"async function revokeLink":   {"guardEpoch()", "actionError(e, alive)", "if (!alive()) return;"},
		"async function customSubmit": {"guardEpoch()", "customErrorMsg(e, alive)", "if (!alive()) return;"},
		"async function folderAction": {"guardEpoch()", "finishFolderAction(alive, err,"},
	} {
		i := strings.Index(src, fn)
		if i < 0 {
			t.Fatalf("%s tidak ada", fn)
		}
		body := src[i:min(len(src), i+1100)]
		if j := strings.Index(body[10:], "\nasync function "); j > 0 {
			body = body[:j+10]
		}
		for _, w := range want {
			if !strings.Contains(body, w) {
				t.Fatalf("%s harus memuat %q", fn, w)
			}
		}
	}
	if strings.Contains(src[strings.Index(src, "async function folderAction"):][:700], "showLogin()") {
		t.Fatal("folderAction tidak boleh memanggil showLogin() langsung (lewat finishFolderAction yang mengecek alive())")
	}
	js := block(t, src, "msg-logic") + block(t, src, "share-logic") + block(t, src, "session-logic") + `
const assert = require('assert');
const els = { msg: { textContent: '' }, app: { hidden: false }, 'share-dialog': { open: false }, 'custom-dialog': { open: false } };
const $ = (id) => els[id];
function abandonRefreshes() {}
let login = 0; function showLogin() { login++; dropPendingUi(); }
const e401 = new Error('tidak login'); e401.status = 401;
(async () => {
  // Aksi dimulai di sesi lama, sesi lalu habis dan pemilik login lagi (epoch baru), baru 401 lama tiba.
  const stale = guardEpoch();
  dropPendingUi();
  const fresh = guardEpoch(); login = 0; setMsg('');
  actionError(e401, stale); assert.strictEqual(login, 0, 'actionError: 401 lama tak boleh showLogin');
  actionError(new Error('gagal'), stale); assert.strictEqual(els.msg.textContent, '');
  assert.strictEqual(customErrorMsg(e401, stale), null); assert.strictEqual(login, 0);
  assert.strictEqual(customErrorMsg(new Error('x'), stale), null);
  let refreshes = 0; const refresh = () => { refreshes++; };
  finishFolderAction(stale, e401, refresh); assert.strictEqual(login, 0, 'folderAction: 401 lama'); assert.strictEqual(refreshes, 0);
  // Sesi sekarang: 401 -> layar login (tanpa refresh); galat lain -> pesan + refresh.
  finishFolderAction(fresh, e401, refresh); assert.strictEqual(login, 1); assert.strictEqual(refreshes, 0);
  const f2 = guardEpoch(); setMsg('');
  finishFolderAction(f2, new Error('gagal jalan'), refresh);
  assert.strictEqual(els.msg.textContent, 'gagal jalan'); assert.strictEqual(refreshes, 1);
  login = 0; const f3 = guardEpoch(); actionError(e401, f3); assert.strictEqual(login, 1);
  assert.strictEqual(customErrorMsg(e401, guardEpoch()), null); assert.strictEqual(login, 2);
})().catch((e) => { console.error(e); process.exit(1); });
`
	runNode(t, js)
}

// Putaran 20, V1: respons /api/open yang tiba sesudah sesi berganti menutup tab dan tidak membuka url sesi lama.
func TestUIOpenProjectAfterSessionChangeClosesTab(t *testing.T) {
	src := appJS(t)
	i := strings.Index(src, "async function openProject")
	if i < 0 || !strings.Contains(src[i:min(len(src), i+900)], "finishOpen(alive, w, url)") {
		t.Fatal("openProject harus memakai finishOpen(alive, w, url)")
	}
	js := block(t, src, "msg-logic") + block(t, src, "share-logic") + block(t, src, "session-logic") + `
const assert = require('assert');
const els = { msg: { textContent: '' }, app: { hidden: false }, 'share-dialog': { open: false }, 'custom-dialog': { open: false } };
const $ = (id) => els[id];
function abandonRefreshes() {}
function showLogin() { dropPendingUi(); }
const tab = () => ({ location: null, closed: 0, close() { this.closed++; } });
// Sesi sama: tab diarahkan ke url.
let alive = guardEpoch(); let w = tab();
finishOpen(alive, w, 'https://x/?t=1'); assert.strictEqual(w.location, 'https://x/?t=1'); assert.strictEqual(w.closed, 0);
// Sesi berganti selama menunggu: tab ditutup, url tidak dibuka, tak ada pesan.
alive = guardEpoch(); w = tab(); showLogin(); setMsg('');
finishOpen(alive, w, 'https://x/?t=2'); assert.strictEqual(w.location, null); assert.strictEqual(w.closed, 1);
assert.strictEqual(els.msg.textContent, '');
finishOpen(alive, null, 'https://x/?t=3'); assert.strictEqual(els.msg.textContent, '', 'tanpa tab dan sesi lama: diam');
// Popup diblokir (w null) di sesi yang sama: pesan.
alive = guardEpoch(); finishOpen(alive, null, 'https://x/?t=4'); assert.strictEqual(els.msg.textContent, 'Popup diblokir browser.');
`
	runNode(t, js)
}
