'use strict';
// Semua data dari server dirender dengan textContent (tanpa menyisipkan HTML mentah).

const $ = (id) => document.getElementById(id);
const POLL_MS = 3000;
const MAX_LOG_LINES = 1000;
// BEGIN timeouts (diuji lewat node di internal/web/ui_logic_test.go; jangan memakai DOM di blok ini)
const API_TIMEOUT_MS = 8000; // batas waktu GET dan endpoint cepat: yang menggantung akhirnya selesai (galat), bukan selamanya
// Stop dan Restart di server sah berjalan lebih lama dari 8 detik (Stop sampai ~9 dtk: SIGTERM 5 + SIGKILL 3 + 1;
// Restart sampai ~19 dtk: Stop + batas Start 10). Batas UI harus di atas itu (tes membandingkannya dengan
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

function setMsg(text) { $('msg').textContent = text || ''; }

// Penanda aksi pemilik terakhir: aksi yang menulis ulang pesannya sesudah menunggu (revokeAll) tidak boleh
// menimpa pesan aksi yang lebih baru. Setiap aksi memulai dengan startAction() (menghapus pesan lama).
let actionSeq = 0;
function startAction() { setMsg(''); return ++actionSeq; }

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
  closeLog();
  $('app').hidden = true;
  $('login').hidden = false;
}

// BEGIN pure-skipped (diuji lewat node di internal/web/ui_logic_test.go; jangan memakai DOM di blok ini)
// Port riwayat project berhenti yang dilewati karena kini dipakai proses lain (keputusan pemilik 2026-12-19).
function skippedText(skipped) {
  if (!skipped || skipped.length === 0) return '';
  return skipped.map((s) => 'Port ' + s.port + ' dilewati (sedang dipakai ' + s.by + ')').join('; ');
}
function revokeConfirmText(ports, skipped) {
  const head = ports.length ? 'Cabut semua akses ke port ' + ports.join(', ') + '?' : 'Tidak ada port yang bisa dicabut.';
  const sk = skippedText(skipped);
  return sk ? head + '\n' + sk + '. Cabut lewat barisnya sendiri bila perlu.' : head;
}
// Port yang dicabut: `ports` dari server. Cadangan [port] hanya bila server tak mengirim ports DAN tak ada port
// yang dilewati (kalau semua dilewati, tidak ada yang boleh dicabut).
function revokePortsOf(port, ports, skipped) {
  if (ports && ports.length) return ports;
  return (!skipped || skipped.length === 0) && port > 0 ? [port] : [];
}
// END pure-skipped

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
  try { data = await loadAll(); } catch (e) { if (seq === refreshSeq) onRefreshError(e); return; }
  if (seq === refreshSeq) applyRefresh(data);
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

function onRefreshError(e) {
  if (e.status === 401) showLogin(); else setMsg(e.message);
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
  li.append(info, actionsFor(f.name, f.port, true, f.ports, f.skippedPorts));
  return li;
}

// Buka/Bagikan hanya saat project melayani (enabled); "Cabut semua akses" mencabut semua port di `ports`
// (saat stopped/exited: port tetap DAN beberapa port listen sah terakhir; tetap per-port, bukan per-folder).
function actionsFor(name, port, enabled, ports, skipped) {
  const box = el('div', undefined, 'actions');
  const revokePorts = revokePortsOf(port, ports, skipped);
  box.append(
    button('Buka', () => openProject(port), undefined, !enabled),
    button('Bagikan', () => openShare(name, port), undefined, !enabled),
    button('Cabut semua akses', () => revokeAll(revokePorts, skipped), 'danger', revokePorts.length === 0),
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
  const share = actionsFor(f.name, f.port, f.state === 'running', f.ports, f.skippedPorts);
  li.append(share);
  const sk = skippedText(f.skippedPorts);
  if (sk) li.append(el('small', sk + '.', 'skipped'));
  return li;
}

async function folderAction(name, action, body) {
  startAction();
  try {
    await api('POST', '/api/folders/' + encodeURIComponent(name) + '/' + action, body, actionTimeoutMs(action));
  } catch (e) {
    if (e.status === 401) { showLogin(); return; }
    setMsg(e.message);
  }
  refreshFresh();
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
  // Tab dibuka dulu (saat klik) supaya tidak diblokir popup blocker.
  const w = window.open('', '_blank');
  if (w) w.opener = null;
  try {
    const { url } = await api('POST', '/api/open', { port });
    if (w) w.location = url; else setMsg('Popup diblokir browser.');
  } catch (e) {
    if (w) w.close();
    if (e.status === 401) showLogin(); else setMsg(e.message);
  }
}

async function revokeLink(id) {
  startAction();
  try { await api('DELETE', '/api/links/' + id); await refreshFresh(); } catch (e) { setMsg(e.message); }
}

async function revokeAll(ports, skipped) {
  if (!confirm(revokeConfirmText(ports, skipped))) return;
  const seq = startAction();
  // Lanjutkan semua port walau ada yang gagal, lalu laporkan mana yang berhasil dan mana yang gagal.
  const res = await Promise.allSettled(ports.map((port) => api('POST', '/api/ports/' + port + '/revoke-all', {})));
  const okPorts = ports.filter((_, i) => res[i].status === 'fulfilled');
  const failed = ports.map((port, i) => ({ port, r: res[i] })).filter((x) => x.r.status === 'rejected');
  if (failed.some((x) => x.r.reason && x.r.reason.status === 401)) { showLogin(); return; }
  const skippedMsg = skippedText(skipped);
  const msg = (failed.length
    ? 'Gagal mencabut port ' + failed.map((x) => x.port + ' (' + ((x.r.reason && x.r.reason.message) || 'galat') + ')').join(', ') +
      (okPorts.length ? '; berhasil: ' + okPorts.join(', ') : '') + '.'
    : 'Akses ke port ' + okPorts.join(', ') + ' dicabut.') + (skippedMsg ? ' ' + skippedMsg + '.' : '');
  setMsg(msg); // tampil segera (tidak menunggu refresh yang bisa menggantung)
  // Refresh yang sedang jalan bisa menimpa pesan dengan galat poll atau memuat data sebelum pencabutan:
  // tunggu yang berjalan, refresh baru, lalu tulis ulang pesannya (kecuali pemilik sudah memulai aksi lain).
  await refreshFresh();
  if (seq === actionSeq) setMsg(msg);
}

// ---- dialog bagikan ----
let sharePort = 0;

function openShare(name, port) {
  sharePort = port;
  $('share-title').textContent = 'Bagikan ' + name + ' (:' + port + ')';
  $('share-label').value = '';
  $('share-url').value = '';
  $('share-result').hidden = true;
  $('share-create').hidden = false;
  $('share-dialog').showModal();
}

$('share-create').addEventListener('click', async () => {
  startAction();
  try {
    const res = await api('POST', '/api/links', { port: sharePort, label: $('share-label').value });
    if (!res || !res.url) throw new Error('respons server tidak valid');
    $('share-url').value = res.url;
    $('share-result').hidden = false;
    $('share-create').hidden = true;
    refreshFresh();
  } catch (e) { setMsg(e.message); $('share-dialog').close(); }
});

$('share-copy').addEventListener('click', async () => {
  const u = $('share-url');
  try { await navigator.clipboard.writeText(u.value); } catch (_) { u.select(); document.execCommand('copy'); }
});

// URL dihapus dari DOM saat dialog ditutup: hanya tampil sekali.
$('share-dialog').addEventListener('close', () => { $('share-url').value = ''; });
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
  try {
    await api(method, path, Object.assign({}, body, { password: pw }));
    resetCustomForm();
    await refreshFresh();
    renderCustomList();
  } catch (e) {
    $('custom-msg').textContent = e.message;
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
