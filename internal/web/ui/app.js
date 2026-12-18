'use strict';
// Semua data dari server dirender dengan textContent (tanpa menyisipkan HTML mentah).

const $ = (id) => document.getElementById(id);

function setMsg(text) { $('msg').textContent = text || ''; }

async function api(method, path, body) {
  const res = await fetch(path, {
    method,
    headers: { 'Content-Type': 'application/json' },
    body: body === undefined ? undefined : JSON.stringify(body),
    credentials: 'same-origin',
  });
  let data = null;
  try { data = await res.json(); } catch (_) { /* tanpa body */ }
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

function button(text, onClick, cls) {
  const b = el('button', text, cls);
  b.type = 'button';
  b.addEventListener('click', onClick);
  return b;
}

function showLogin() {
  $('app').hidden = true;
  $('login').hidden = false;
}

async function refresh() {
  try {
    const projects = await api('GET', '/api/projects');
    const links = await api('GET', '/api/links');
    $('login').hidden = true;
    $('app').hidden = false;
    renderProjects(projects);
    renderLinks(links);
  } catch (e) {
    if (e.status === 401) { showLogin(); return; }
    setMsg(e.message);
  }
}

function renderProjects(list) {
  const ul = $('projects');
  ul.replaceChildren();
  if (list.length === 0) ul.append(el('li', 'Tidak ada server dev yang berjalan.'));
  for (const p of list) {
    const li = el('li');
    const info = el('div', undefined, 'grow');
    info.append(el('strong', p.name), el('small', ':' + p.port + (p.cmd ? ' · ' + p.cmd : '')));
    li.append(
      info,
      button('Buka', () => openProject(p.port)),
      button('Bagikan', () => openShare(p)),
      button('Cabut semua akses', () => revokeAll(p.port), 'danger'),
    );
    ul.append(li);
  }
}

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
  setMsg('');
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
  setMsg('');
  try { await api('DELETE', '/api/links/' + id); await refresh(); } catch (e) { setMsg(e.message); }
}

async function revokeAll(port) {
  if (!confirm('Cabut semua akses ke port ' + port + '?')) return;
  setMsg('');
  try { await api('POST', '/api/ports/' + port + '/revoke-all', {}); await refresh(); } catch (e) { setMsg(e.message); }
}

// ---- dialog bagikan ----
let sharePort = 0;

function openShare(p) {
  sharePort = p.port;
  $('share-title').textContent = 'Bagikan ' + p.name + ' (:' + p.port + ')';
  $('share-label').value = '';
  $('share-url').value = '';
  $('share-result').hidden = true;
  $('share-create').hidden = false;
  $('share-dialog').showModal();
}

$('share-create').addEventListener('click', async () => {
  try {
    const res = await api('POST', '/api/links', { port: sharePort, label: $('share-label').value });
    $('share-url').value = res.url;
    $('share-result').hidden = false;
    $('share-create').hidden = true;
    refresh();
  } catch (e) { setMsg(e.message); $('share-dialog').close(); }
});

$('share-copy').addEventListener('click', async () => {
  const u = $('share-url');
  try { await navigator.clipboard.writeText(u.value); } catch (_) { u.select(); document.execCommand('copy'); }
});

// URL dihapus dari DOM saat dialog ditutup: hanya tampil sekali.
$('share-dialog').addEventListener('close', () => { $('share-url').value = ''; });
$('share-close').addEventListener('click', () => $('share-dialog').close());

// ---- login / logout ----
$('login-form').addEventListener('submit', async (ev) => {
  ev.preventDefault();
  setMsg('');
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
