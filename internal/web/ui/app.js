'use strict';
// Semua data dari server dirender dengan textContent (tanpa menyisipkan HTML mentah).

const $ = (id) => document.getElementById(id);
const POLL_MS = 3000;
const MAX_LOG_LINES = 1000;
// BEGIN timeouts (diuji lewat node di internal/web/ui_logic_test.go; jangan memakai DOM di blok ini)
const API_TIMEOUT_MS = 8000; // batas waktu GET dan endpoint cepat: yang menggantung akhirnya selesai (galat), bukan selamanya
// Stop dan Restart di server sah berjalan lebih lama dari 8 detik (Stop sampai ~11 dtk: SIGTERM 5 + SIGKILL 3 + 1 +
// tunggu log 1 + margin 1; Restart sampai ~21 dtk: Stop + batas Start 10; lihat runner.MaxStopDuration/MaxRestartDuration). Batas UI harus di atas itu (tes membandingkannya dengan
// runner.MaxStopDuration dan runner.MaxRestartDuration), kalau tidak aksi yang sukses tampak "tidak menjawab".
const STOP_TIMEOUT_MS = 15000;
const RESTART_TIMEOUT_MS = 30000;
function actionTimeoutMs(action) {
  if (action === 'stop') return STOP_TIMEOUT_MS;
  if (action === 'restart') return RESTART_TIMEOUT_MS;
  return API_TIMEOUT_MS;
}
// END timeouts
const REFRESH_WAIT_MS = API_TIMEOUT_MS + 2000; // batas menunggu refresh yang sedang jalan; > timeout GET jadi promise lama pasti selesai (refresh hanya berisi GET)

// BEGIN msg-logic (diuji lewat node; `$` disediakan pemanggil)
// Pesan yang berasal dari poll/refresh (galat jaringan) ditandai dan dihapus HANYA oleh refresh sukses berikutnya;
// pesan aksi pemilik (setMsg tanpa fromPoll) tidak ikut terhapus.
let msgFromPoll = false;
function setMsg(text, fromPoll) {
  $('msg').textContent = text || '';
  msgFromPoll = !!(fromPoll && text);
}
function clearPollMsg() { if (msgFromPoll) setMsg(''); }
// END msg-logic

// BEGIN session-logic (diuji lewat node; `$`, setMsg, abandonRefreshes disediakan blok lain atau pemanggil)
// Penanda aksi pemilik terakhir: aksi yang menulis ulang pesannya sesudah menunggu (revokeAll) tidak boleh
// menimpa pesan aksi yang lebih baru. Setiap aksi memulai dengan startAction() (menghapus pesan lama).
let actionSeq = 0;
function startAction() { setMsg(''); return ++actionSeq; }

// Nomor sesi UI: naik di dropPendingUi (logout/401). Aksi yang menunggu jaringan menangkap guardEpoch() di
// awal dan, sesudah menunggu, tidak boleh menulis pesan atau me-refresh bila sesi sudah berganti (layar login).
// Terpisah dari actionSeq (yang hanya menandai aksi pemilik terbaru dalam sesi yang sama).
let uiEpoch = 0;
function guardEpoch() { const e = uiEpoch; return () => e === uiEpoch; }

// Akhir revokeAll: pesan hasil tampil segera, lalu ditulis ulang sesudah refresh (kecuali ada aksi lain yang lebih baru).
async function reportRevoke(alive, seq, msg, refreshFn) {
  if (!alive()) return;
  setMsg(msg);
  await refreshFn();
  if (alive() && seq === actionSeq) setMsg(msg);
}

// Akhir aksi folder (Jalankan/Stop/Restart): err = galat aksi (atau null). 401 dari sesi LAMA (alive() false) tidak
// boleh menutup sesi yang baru login; 401 dari sesi sekarang -> layar login tanpa refresh.
function finishFolderAction(alive, err, refreshFn) {
  if (!alive()) return;
  if (err && err.status === 401) { showLogin(); return; }
  if (err) setMsg(err.message);
  refreshFn();
}

// Link bagikan selesai dibuat padahal dialognya sudah ditutup/berganti. Pesan hanya ditulis bila UI masih di layar
// utama dan belum ada aksi lain yang lebih baru (seq = actionSeq saat tombol diklik); refresh tetap jalan agar
// link baru muncul di daftar.
function lateShare(alive, seq, refreshFn) {
  if (!alive()) return;
  if (seq === actionSeq && !$('app').hidden) setMsg('Link dibuat, tetapi dialog sudah ditutup; lihat daftar link aktif.');
  refreshFn();
}

// Respons /api/open tiba: tab `w` (dibuka saat klik) diarahkan ke url. Bila sesi sudah berganti selama menunggu
// (alive() false), tab ditutup dan url (milik sesi lama) tidak dibuka.
function finishOpen(alive, w, url) {
  if (!alive()) { if (w) w.close(); return; }
  if (w) w.location = url; else setMsg('Popup diblokir browser.');
}

// Galat endpoint yang meminta password ulang (custom command): 401 = sesi habis (checkPassword membalas 403 untuk
// password salah) -> layar login dan tak ada pesan; selain itu pesannya untuk #custom-msg.
// alive = guardEpoch() dari awal aksi: bila sesi sudah berganti, galat lama diabaikan (null, tanpa showLogin).
function customErrorMsg(e, alive) {
  if (!alive()) return null;
  if (e.status === 401) { showLogin(); return null; }
  return e.message;
}

// Sesi habis (401) atau keluar: buang semua yang tertunda supaya tidak muncul di layar login: refresh yang jalan,
// pesan aksi yang menunggu (actionSeq naik: revokeAll tidak menulis ulang pesannya), pesan yang sudah tampil
// (#msg ada di luar #app, jadi terlihat di layar login), dan dialog modal yang masih terbuka di atasnya.
function dropPendingUi() {
  abandonRefreshes();
  uiEpoch++;
  shareClosed(); // sinkron: jangan menunggu event `close` dialog yang asinkron (respons "Buat link" bisa tiba di antaranya)
  actionSeq++;
  setMsg('');
  for (const id of ['share-dialog', 'custom-dialog']) {
    const d = $(id);
    if (d && d.open) d.close();
  }
}

// Galat aksi pemilik: 401 -> layar login; selain itu tampilkan pesannya. Galat dari sesi yang sudah berganti
// (alive() false) diabaikan: 401 lama tidak boleh menutup sesi yang baru login.
function actionError(e, alive) {
  if (!alive()) return;
  if (e.status === 401) showLogin(); else setMsg(e.message);
}
// END session-logic

async function api(method, path, body, timeoutMs = API_TIMEOUT_MS) {
  let res;
  const timeoutMsg = () => new Error('server tidak menjawab (batas waktu ' + timeoutMs / 1000 + ' detik)');
  try {
    res = await fetch(path, {
      method,
      headers: { 'Content-Type': 'application/json' },
      body: body === undefined ? undefined : JSON.stringify(body),
      credentials: 'same-origin',
      signal: AbortSignal.timeout(timeoutMs),
    });
  } catch (e) {
    if (e && e.name === 'TimeoutError') throw timeoutMsg();
    throw e;
  }
  let data = null;
  try {
    data = await res.json();
  } catch (e) {
    // Hanya body kosong/bukan JSON yang ditelan. Batas waktu saat membaca body adalah galat (bukan "tanpa body"),
    // kalau tidak pemanggil menerima data=null seolah sukses.
    if (e && e.name === 'TimeoutError') throw timeoutMsg();
  }
  if (!res.ok) {
    const err = new Error((data && data.error) || 'terjadi kesalahan');
    err.status = res.status;
    throw err;
  }
  return data;
}

function el(tag, text, cls) {
  const e = document.createElement(tag);
  if (text !== undefined) e.textContent = text;
  if (cls) e.className = cls;
  return e;
}

function button(text, onClick, cls, disabled) {
  const b = el('button', text, cls);
  b.type = 'button';
  b.disabled = !!disabled;
  b.addEventListener('click', onClick);
  return b;
}

function showLogin() {
  dropPendingUi(); // poll/pesan/dialog yang tertunda tidak boleh muncul lagi sesudah logout/401
  closeLog();
  $('app').hidden = true;
  $('login').hidden = false;
}

// BEGIN revoke-logic (diuji lewat node di internal/web/ui_logic_test.go; jangan memakai DOM di blok ini)
// project (nama folder) diisi untuk tombol di baris project: hanya link milik folder itu yang dicabut (per port DAN
// project; keputusan pemilik 2026-12-19), bukan link project lain di port yang sama. Baris manual: per port.
function revokeConfirmText(ports, project) {
  const scope = project ? ' (hanya link project ' + project + ')' : '';
  return ports.length ? 'Cabut semua akses ke port ' + ports.join(', ') + scope + '?' : 'Tidak ada port yang bisa dicabut.';
}
function revokeBody(project) { return project ? { project } : {}; }
// Port yang dicabut: `ports` dari server (stopped/exited: port tetap + riwayat); cadangan [port] bila tak ada.
function revokePortsOf(port, ports) {
  if (ports && ports.length) return ports;
  return port > 0 ? [port] : [];
}
// outcomes[i] = { ok: true, revoked: <jumlah dari server, bisa undefined> } atau { ok: false, message }.
// Semua berhasil tetapi jumlah yang dicabut 0 -> pesan netral (jangan mengaku "dicabut" bila tak ada link aktif).
function revokeSummary(ports, outcomes) {
  const okPorts = ports.filter((_, i) => outcomes[i].ok);
  const failed = ports.map((port, i) => ({ port, o: outcomes[i] })).filter((x) => !x.o.ok);
  if (failed.length) {
    return 'Gagal mencabut port ' + failed.map((x) => x.port + ' (' + (x.o.message || 'galat') + ')').join(', ') +
      (okPorts.length ? '; berhasil: ' + okPorts.join(', ') : '') + '.';
  }
  const known = outcomes.every((o) => typeof o.revoked === 'number');
  if (known && outcomes.reduce((n, o) => n + o.revoked, 0) === 0) return 'Tidak ada akses aktif untuk dicabut.';
  return 'Akses ke port ' + okPorts.join(', ') + ' dicabut.';
}
// END revoke-logic

// ---- daftar folder ----
let folders = [];
const chosen = {}; // nama folder -> id perintah yang dipilih (bertahan antar refresh)
// BEGIN refresh-logic (diuji lewat node; jangan memakai DOM di blok ini)
let refreshing = null; // promise refresh yang sedang jalan (dipakai ulang oleh pemanggil lain)

// Nomor urut refresh: hasil DAN galat refresh lama (mis. yang dilepas refreshFresh karena menggantung) diabaikan bila
// sudah ada refresh yang lebih baru, supaya data lama tidak menimpa data baru.
let refreshSeq = 0;
async function doRefresh() {
  const seq = ++refreshSeq;
  let data;
  try { data = await loadAll(); } catch (e) { if (seq === refreshSeq) pollError(e); return; }
  if (seq === refreshSeq) { clearPollMsg(); applyRefresh(data); }
}

function pollError(e) {
  if (e.status === 401) showLogin(); else setMsg(e.message, true);
}

// Buang semua refresh yang sedang jalan: hasil dan galatnya diabaikan (dipakai showLogin).
function abandonRefreshes() {
  refreshing = null;
  refreshSeq++;
}

function refresh() {
  if (!refreshing) {
    const p = doRefresh().finally(() => { if (refreshing === p) refreshing = null; }); // jangan menghapus refresh yang lebih baru
    refreshing = p;
  }
  return refreshing;
}

const within = (p) => Promise.race([p, new Promise((resolve) => setTimeout(resolve, REFRESH_WAIT_MS))]);

// Lepaskan refresh p yang menggantung melewati batas tunggu: poll berikutnya memulai refresh baru (bukan ikut
// menunggu promise macet), dan nomor urut dinaikkan sehingga hasil DAN galat p yang terlambat diabaikan (galat
// macet tak boleh menimpa pesan aksi yang sudah sukses). No-op bila p sudah selesai atau sudah digantikan.
function releaseRefresh(p) {
  if (refreshing === p) {
    refreshing = null;
    refreshSeq++;
  }
}

// Muat data yang pasti diambil SESUDAH pemanggil mengubah sesuatu: tunggu refresh yang sedang jalan (data-nya
// bisa lebih lama dari perubahan), lalu refresh baru. Tanpa refresh yang sedang jalan hanya satu refresh.
// Tidak pernah menolak (refresh menangkap galatnya) dan tidak menunggu lebih dari REFRESH_WAIT_MS per langkah.
// Refresh lama DAN refresh barunya sendiri dilepas (releaseRefresh) bila masih menggantung setelah batas tunggu.
async function refreshFresh() {
  const cur = refreshing;
  if (cur) {
    await within(cur);
    releaseRefresh(cur);
  }
  const next = refresh();
  await within(next);
  releaseRefresh(next);
}
// END refresh-logic

async function loadAll() {
  const [list, links] = await Promise.all([api('GET', '/api/folders'), api('GET', '/api/links')]);
  if (!Array.isArray(list) || !Array.isArray(links)) throw new Error('respons server tidak valid');
  return { list, links };
}

function applyRefresh({ list, links }) {
  folders = list;
  $('login').hidden = true;
  $('app').hidden = false;
  renderFolders();
  renderLinks(links);
  if ($('custom-dialog').open) renderCustomList();
}

// Polling hanya saat tab terlihat dan sudah login.
setInterval(() => {
  if (document.visibilityState === 'visible' && !$('app').hidden && !$('share-dialog').open) refresh();
}, POLL_MS);
document.addEventListener('visibilitychange', () => {
  if (document.visibilityState === 'visible' && !$('app').hidden) refresh();
});

function stateBadge(f) {
  return el('span', f.state, 'badge ' + f.state);
}

function renderFolders() {
  const ul = $('projects');
  // Jangan menutup dropdown perintah yang sedang dipilih pengguna.
  if (document.activeElement && document.activeElement.tagName === 'SELECT' && ul.contains(document.activeElement)) return;
  ul.replaceChildren();
  if (folders.length === 0) ul.append(el('li', 'Tidak ada project atau server dev.'));
  for (const f of folders) ul.append(f.external ? externalRow(f) : folderRow(f));
}

function externalRow(f) {
  const li = el('li', undefined, 'wrap');
  const info = el('div', undefined, 'grow');
  info.append(el('strong', f.name), document.createTextNode(' '), el('span', 'manual', 'tag'),
    el('small', ':' + f.port + (f.cmd ? ' · ' + f.cmd : '')));
  li.append(info, actionsFor(f.name, f.port, true, f.ports)); // baris manual: per port, tanpa project
  return li;
}

// Buka/Bagikan hanya saat project melayani (enabled); "Cabut semua akses" mencabut semua port di `ports`
// (saat stopped/exited: port tetap DAN beberapa port listen sah terakhir). Tombol di baris project mencabut per port
// DAN project (hanya link milik folder itu); di baris manual per port.
function actionsFor(name, port, enabled, ports, project) {
  const box = el('div', undefined, 'actions');
  const revokePorts = revokePortsOf(port, ports);
  box.append(
    button('Buka', () => openProject(port), undefined, !enabled),
    button('Bagikan', () => openShare(name, port), undefined, !enabled),
    button('Cabut semua akses', () => revokeAll(revokePorts, project), 'danger', revokePorts.length === 0),
  );
  return box;
}

function folderRow(f) {
  const li = el('li', undefined, 'wrap');
  const info = el('div', undefined, 'grow');
  const head = el('div');
  head.append(el('strong', f.name), document.createTextNode(' '), stateBadge(f));
  info.append(head);
  const bits = [];
  if (f.port) bits.push(':' + f.port);
  const running = (f.commands || []).find((c) => c.id === f.commandId);
  if (running && f.state !== 'stopped') bits.push('perintah: ' + (running.custom ? '[custom] ' : '') + running.label);
  if (f.note) bits.push(f.note);
  if (f.state === 'blocked') bits.push('bind terblokir: server harus listen di 127.0.0.1, bukan 0.0.0.0 atau ::1');
  if (f.exitErr) bits.push('berhenti: ' + f.exitErr);
  if (bits.length) info.append(el('small', bits.join(' · ')));
  li.append(info);

  const cmds = f.commands || [];
  const active = f.state === 'starting' || f.state === 'running' || f.state === 'blocked';
  const box = el('div', undefined, 'actions');
  if (!cmds.find((c) => c.id === chosen[f.name])) chosen[f.name] = cmds.length ? cmds[0].id : '';
  let sel = null;
  if (cmds.length > 1) {
    sel = el('select');
    for (const c of cmds) {
      const o = el('option', (c.custom ? '[custom] ' : '') + c.label);
      o.value = c.id;
      sel.append(o);
    }
    sel.value = chosen[f.name];
    sel.addEventListener('change', () => { chosen[f.name] = sel.value; });
    box.append(sel);
  } else if (cmds.length === 1) {
    box.append(el('span', cmds[0].label, 'tag'));
  }
  const hasCmd = cmds.length > 0;
  box.append(
    button('Jalankan', () => folderAction(f.name, 'start', { commandId: chosen[f.name] }), undefined, active || !hasCmd),
    // Stop juga aktif saat exited: server idempoten, dan Stop melepas pipa log proses lepas grup (lihat runner.closeLog).
    button('Stop', () => folderAction(f.name, 'stop', {}), 'danger', !(active || f.state === 'exited')),
    // Restart memakai perintah yang sedang/terakhir jalan (diputuskan server), bukan pilihan dropdown.
    button('Restart', () => folderAction(f.name, 'restart', {}), undefined, !f.commandId),
    button('Log', () => openLog(f.name)),
    button('Perintah custom', () => openCustom(f.name)),
  );
  li.append(box);
  const share = actionsFor(f.name, f.port, f.state === 'running', f.ports, f.name);
  li.append(share);
  return li;
}

async function folderAction(name, action, body) {
  startAction();
  const alive = guardEpoch();
  let err = null;
  try {
    await api('POST', '/api/folders/' + encodeURIComponent(name) + '/' + action, body, actionTimeoutMs(action));
  } catch (e) {
    err = e; // 401 ditangani finishFolderAction (hanya bila sesinya masih sama)
  }
  finishFolderAction(alive, err, refreshFresh);
}

// ---- link aktif ----
function renderLinks(list) {
  const ul = $('links');
  ul.replaceChildren();
  if (list.length === 0) ul.append(el('li', 'Belum ada link aktif.'));
  for (const l of list) {
    const li = el('li');
    const info = el('div', undefined, 'grow');
    info.append(
      el('strong', l.project + ' :' + l.port),
      el('small', (l.label ? l.label + ' · ' : '') + 'berlaku sampai ' + new Date(l.expiresAt).toLocaleString()),
    );
    li.append(info, button('Cabut', () => revokeLink(l.id), 'danger'));
    ul.append(li);
  }
}

async function openProject(port) {
  startAction();
  const alive = guardEpoch();
  // Tab dibuka dulu (saat klik) supaya tidak diblokir popup blocker.
  const w = window.open('', '_blank');
  if (w) w.opener = null;
  try {
    const { url } = await api('POST', '/api/open', { port });
    finishOpen(alive, w, url);
  } catch (e) {
    if (w) w.close();
    actionError(e, alive);
  }
}

async function revokeLink(id) {
  startAction();
  const alive = guardEpoch();
  try {
    await api('DELETE', '/api/links/' + id);
    if (!alive()) return; // sesi berganti selama menunggu: jangan me-refresh layar login
    await refreshFresh();
  } catch (e) { actionError(e, alive); }
}

async function revokeAll(ports, project) {
  if (!confirm(revokeConfirmText(ports, project))) return;
  const alive = guardEpoch();
  const seq = startAction();
  // Lanjutkan semua port walau ada yang gagal, lalu laporkan mana yang berhasil dan mana yang gagal.
  const res = await Promise.allSettled(ports.map((port) => api('POST', '/api/ports/' + port + '/revoke-all', revokeBody(project))));
  if (!alive()) return; // sesi sudah berganti selama menunggu (logout/401): jangan tulis apa pun ke layar login
  if (res.some((r) => r.status === 'rejected' && r.reason && r.reason.status === 401)) { showLogin(); return; }
  const outcomes = res.map((r) => (r.status === 'fulfilled'
    ? { ok: true, revoked: r.value && r.value.revoked }
    : { ok: false, message: (r.reason && r.reason.message) || 'galat' }));
  // Refresh yang sedang jalan bisa menimpa pesan dengan galat poll atau memuat data sebelum pencabutan: reportRevoke
  // menampilkan pesan segera, menunggu refresh baru, lalu menulis ulang (kecuali pemilik sudah memulai aksi lain).
  await reportRevoke(alive, seq, revokeSummary(ports, outcomes), refreshFresh);
}

// ---- dialog bagikan ----
// BEGIN share-logic (diuji lewat node; jangan memakai DOM di blok ini)
// Nomor urut per pembukaan dialog: respons "Buat link" yang tiba sesudah dialog ditutup atau dibuka untuk project lain
// tidak boleh menampilkan URL-nya di dialog yang sekarang. Selama request, tombol dimatikan (klik ganda = dua link).
let shareSeq = 0;
function shareOpened() { return ++shareSeq; }
function shareClosed() { return ++shareSeq; }
async function runShareCreate(call, ui) {
  if (ui.busy()) return;
  const mine = shareSeq;
  ui.setBusy(true);
  try {
    const res = await call();
    if (!res || !res.url) throw new Error('respons server tidak valid');
    if (mine !== shareSeq) { ui.late(); return; }
    ui.show(res.url);
  } catch (e) {
    if (mine === shareSeq) ui.fail(e);
  } finally {
    if (mine === shareSeq) ui.setBusy(false);
  }
}
// END share-logic

let sharePort = 0;

function openShare(name, port) {
  shareOpened();
  sharePort = port;
  $('share-title').textContent = 'Bagikan ' + name + ' (:' + port + ')';
  $('share-label').value = '';
  $('share-url').value = '';
  $('share-result').hidden = true;
  $('share-create').hidden = false;
  $('share-create').disabled = false;
  $('share-dialog').showModal();
}

$('share-create').addEventListener('click', () => {
  if ($('share-create').disabled) return;
  const seq = startAction();
  const alive = guardEpoch();
  const port = sharePort, label = $('share-label').value;
  return runShareCreate(() => api('POST', '/api/links', { port, label }), {
    busy: () => $('share-create').disabled,
    setBusy: (b) => { $('share-create').disabled = b; },
    show: (url) => {
      $('share-url').value = url;
      $('share-result').hidden = false;
      $('share-create').hidden = true;
      refreshFresh();
    },
    late: () => lateShare(alive, seq, refreshFresh),
    fail: (e) => { actionError(e, alive); $('share-dialog').close(); },
  });
});

$('share-copy').addEventListener('click', async () => {
  const u = $('share-url');
  try { await navigator.clipboard.writeText(u.value); } catch (_) { u.select(); document.execCommand('copy'); }
});

// URL dihapus dari DOM saat dialog ditutup: hanya tampil sekali.
$('share-dialog').addEventListener('close', () => { shareClosed(); $('share-url').value = ''; });
$('share-close').addEventListener('click', () => $('share-dialog').close());

// ---- log (SSE) ----
let logSource = null;

function closeLog() {
  if (logSource) { logSource.close(); logSource = null; }
  $('log-panel').hidden = true;
}

function openLog(name) {
  closeLog();
  const out = $('log-out');
  out.replaceChildren();
  $('log-title').textContent = 'Log: ' + name;
  $('log-panel').hidden = false;
  const es = new EventSource('/api/folders/' + encodeURIComponent(name) + '/log');
  logSource = es;
  es.onmessage = (ev) => {
    const near = out.scrollHeight - out.scrollTop - out.clientHeight < 40;
    let line;
    try { line = JSON.parse(ev.data); } catch (_) { return; }
    out.append(el('div', String(line)));
    while (out.childNodes.length > MAX_LOG_LINES) out.removeChild(out.firstChild);
    if (near) out.scrollTop = out.scrollHeight;
  };
  es.onerror = () => {
    // EventSource mencoba sambung ulang terus (termasuk saat sesi habis); hentikan dan beri tahu.
    if (logSource === es) { es.close(); logSource = null; out.append(el('div', '[log terputus: klik Log untuk menyambung ulang]')); }
  };
}

$('log-close').addEventListener('click', closeLog);

// ---- dialog custom command ----
let customFolder = '';
let editingId = null; // id numerik custom yang sedang diubah, atau null (tambah)

function openCustom(name) {
  customFolder = name;
  resetCustomForm();
  $('custom-title').textContent = 'Perintah custom: ' + name;
  $('custom-msg').textContent = '';
  renderCustomList();
  $('custom-dialog').showModal();
}

function resetCustomForm() {
  editingId = null;
  $('custom-name').value = '';
  $('custom-command').value = '';
  $('custom-password').value = '';
  $('custom-form-title').textContent = 'Tambah perintah';
  $('custom-cancel-edit').hidden = true;
}

function renderCustomList() {
  const ul = $('custom-list');
  ul.replaceChildren();
  const f = folders.find((x) => !x.external && x.name === customFolder);
  const list = ((f && f.commands) || []).filter((c) => c.custom);
  if (list.length === 0) ul.append(el('li', 'Belum ada perintah custom.'));
  for (const c of list) {
    const n = c.id.slice('custom:'.length);
    const li = el('li');
    const info = el('div', undefined, 'grow');
    info.append(el('strong', c.label), el('small', c.command || ''));
    li.append(
      info,
      button('Ubah', () => {
        editingId = n;
        $('custom-name').value = c.label;
        $('custom-command').value = c.command || '';
        $('custom-form-title').textContent = 'Ubah perintah';
        $('custom-cancel-edit').hidden = false;
      }),
      button('Hapus', () => customSubmit('DELETE', '/api/custom/' + n, {}), 'danger'),
    );
    ul.append(li);
  }
}

async function customSubmit(method, path, body) {
  const pw = $('custom-password').value;
  if (!pw) { $('custom-msg').textContent = 'Isi password dulu.'; return; }
  $('custom-msg').textContent = '';
  const alive = guardEpoch();
  try {
    await api(method, path, Object.assign({}, body, { password: pw }));
    if (!alive()) return; // sesi berganti selama menunggu: dialog sudah ditutup, jangan sentuh form atau refresh
    resetCustomForm();
    await refreshFresh();
    renderCustomList();
  } catch (e) {
    const m = customErrorMsg(e, alive);
    if (m === null) return;
    $('custom-msg').textContent = m;
    $('custom-password').value = '';
  }
}

$('custom-save').addEventListener('click', () => {
  const body = { name: $('custom-name').value, command: $('custom-command').value };
  if (editingId) customSubmit('PUT', '/api/custom/' + editingId, body);
  else customSubmit('POST', '/api/folders/' + encodeURIComponent(customFolder) + '/custom', body);
});
$('custom-cancel-edit').addEventListener('click', resetCustomForm);
$('custom-close').addEventListener('click', () => $('custom-dialog').close());
$('custom-dialog').addEventListener('close', () => { $('custom-password').value = ''; });

// ---- login / logout ----
$('login-form').addEventListener('submit', async (ev) => {
  ev.preventDefault();
  startAction();
  try {
    await api('POST', '/api/login', { password: $('password').value, totp: $('totp').value });
    $('password').value = '';
    $('totp').value = '';
    await refresh();
  } catch (e) { setMsg(e.message); }
});

$('logout').addEventListener('click', async () => {
  try { await api('POST', '/api/logout', {}); } catch (_) { /* abaikan */ }
  showLogin();
});

refresh();
